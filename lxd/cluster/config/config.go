package config

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/zitadel/oidc/v3/pkg/oidc"

	"github.com/canonical/lxd/lxd/config"
	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/validate"
)

// Config holds cluster-wide configuration values.
type Config struct {
	m config.Map // Low-level map holding the config values.
}

// Load loads a new Config object with the current cluster configuration
// values fetched from the database.
func Load(ctx context.Context, tx *db.ClusterTx) (*Config, error) {
	// Load current raw values from the database, any error is fatal.
	values, err := tx.Config(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot fetch cluster config from database: %w", err)
	}

	m, err := config.SafeLoad(&ConfigSchema, values)
	if err != nil {
		return nil, fmt.Errorf("failed loading cluster config: %w", err)
	}

	return &Config{m: m}, nil
}

// UserMicrocloud returns whether the user.microcloud key is set.
func (c *Config) UserMicrocloud() bool {
	return c.m.GetString("user.microcloud") != ""
}

// ClusterUUID returns the static cluster UUID.
func (c *Config) ClusterUUID() string {
	return c.m.GetString("volatile.uuid")
}

// BackupsCompressionAlgorithm returns the compression algorithm to use for backups.
func (c *Config) BackupsCompressionAlgorithm() string {
	return c.m.GetString("backups.compression_algorithm")
}

// MetricsAuthentication checks whether metrics API requires authentication.
func (c *Config) MetricsAuthentication() bool {
	return c.m.GetBool("core.metrics_authentication")
}

// BGPASN returns the BGP ASN setting.
func (c *Config) BGPASN() int64 {
	return c.m.GetInt64("core.bgp_asn")
}

// HTTPSAllowedHeaders returns the relevant CORS setting.
func (c *Config) HTTPSAllowedHeaders() string {
	return c.m.GetString("core.https_allowed_headers")
}

// HTTPSAllowedMethods returns the relevant CORS setting.
func (c *Config) HTTPSAllowedMethods() string {
	return c.m.GetString("core.https_allowed_methods")
}

// HTTPSAllowedOrigin returns the relevant CORS setting.
func (c *Config) HTTPSAllowedOrigin() string {
	return c.m.GetString("core.https_allowed_origin")
}

// HTTPSAllowedCredentials returns the relevant CORS setting.
func (c *Config) HTTPSAllowedCredentials() bool {
	return c.m.GetBool("core.https_allowed_credentials")
}

// TrustCACertificates returns whether client certificates are checked
// against a CA.
func (c *Config) TrustCACertificates() bool {
	return c.m.GetBool("core.trust_ca_certificates")
}

// ProxyHTTPS returns the configured HTTPS proxy, if any.
func (c *Config) ProxyHTTPS() string {
	return c.m.GetString("core.proxy_https")
}

// ProxyHTTP returns the configured HTTP proxy, if any.
func (c *Config) ProxyHTTP() string {
	return c.m.GetString("core.proxy_http")
}

// ProxyIgnoreHosts returns the configured ignore-hosts proxy setting, if any.
func (c *Config) ProxyIgnoreHosts() string {
	return c.m.GetString("core.proxy_ignore_hosts")
}

// HTTPSTrustedProxy returns the configured HTTPS trusted proxy setting, if any.
func (c *Config) HTTPSTrustedProxy() string {
	return c.m.GetString("core.https_trusted_proxy")
}

// OfflineThreshold returns the configured heartbeat threshold, i.e. the
// number of seconds before after which an unresponsive node is considered
// offline..
func (c *Config) OfflineThreshold() time.Duration {
	n := c.m.GetInt64("cluster.offline_threshold")
	return time.Duration(n) * time.Second
}

// ImagesMinimalReplica returns the numbers of nodes for cluster images replication.
func (c *Config) ImagesMinimalReplica() int64 {
	return c.m.GetInt64("cluster.images_minimal_replica")
}

// MaxVoters returns the maximum number of members in a cluster that will be
// assigned the voter role.
func (c *Config) MaxVoters() int64 {
	return c.m.GetInt64("cluster.max_voters")
}

// MaxStandBy returns the maximum number of standby members in a cluster that
// will be assigned the stand-by role.
func (c *Config) MaxStandBy() int64 {
	return c.m.GetInt64("cluster.max_standby")
}

// NetworkOVNIntegrationBridge returns the integration OVS bridge to use for OVN networks.
func (c *Config) NetworkOVNIntegrationBridge() string {
	return c.m.GetString("network.ovn.integration_bridge")
}

// NetworkOVNNorthboundConnection returns the OVN northbound database connection string for OVN networks.
func (c *Config) NetworkOVNNorthboundConnection() string {
	return c.m.GetString("network.ovn.northbound_connection")
}

// NetworkOVNSSL returns all three SSL configuration keys needed for a connection.
func (c *Config) NetworkOVNSSL() (caCert string, clientCert string, clientKey string) {
	return c.m.GetString("network.ovn.ca_cert"), c.m.GetString("network.ovn.client_cert"), c.m.GetString("network.ovn.client_key")
}

// ShutdownTimeout returns the number of minutes to wait for running operation to complete
// before LXD server shut down.
func (c *Config) ShutdownTimeout() time.Duration {
	n := c.m.GetInt64("core.shutdown_timeout")
	return time.Duration(n) * time.Minute
}

// ImagesDefaultArchitecture returns the default architecture.
func (c *Config) ImagesDefaultArchitecture() string {
	return c.m.GetString("images.default_architecture")
}

// ImagesCompressionAlgorithm returns the compression algorithm to use for images.
func (c *Config) ImagesCompressionAlgorithm() string {
	return c.m.GetString("images.compression_algorithm")
}

// ImagesAutoUpdateCached returns whether or not to auto update cached images.
func (c *Config) ImagesAutoUpdateCached() bool {
	return c.m.GetBool("images.auto_update_cached")
}

// ImagesAutoUpdateIntervalHours returns interval in hours at which to look for update to cached images.
func (c *Config) ImagesAutoUpdateIntervalHours() int64 {
	return c.m.GetInt64("images.auto_update_interval")
}

// ImagesRemoteCacheExpiryDays returns the number of days after which an unused cached remote image will be flushed.
func (c *Config) ImagesRemoteCacheExpiryDays() int64 {
	return c.m.GetInt64("images.remote_cache_expiry")
}

// InstancesNICHostname returns hostname mode to use for instance NICs.
func (c *Config) InstancesNICHostname() string {
	return c.m.GetString("instances.nic.host_name")
}

// InstancesMigrationStateful returns the whether or not to auto enable migration.stateful for all VM instances.
func (c *Config) InstancesMigrationStateful() bool {
	return c.m.GetBool("instances.migration.stateful")
}

// LokiServer returns all the Loki settings needed to connect to a server.
func (c *Config) LokiServer() (apiURL string, apiCheckReady bool, authUsername string, authPassword string, apiCACert string, instance string, logLevel string, labels []string, types []string) {
	if c.m.GetString("loki.types") != "" {
		types = strings.Split(c.m.GetString("loki.types"), ",")
	}

	if c.m.GetString("loki.labels") != "" {
		labels = strings.Split(c.m.GetString("loki.labels"), ",")
	}

	apiURL = c.m.GetString("loki.api.url")
	apiCheckReady = c.m.GetBool("loki.api.check_ready")
	authUsername = c.m.GetString("loki.auth.username")
	authPassword = c.m.GetString("loki.auth.password")
	apiCACert = c.m.GetString("loki.api.ca_cert")
	instance = c.m.GetString("loki.instance")
	logLevel = c.m.GetString("loki.loglevel")

	return apiURL, apiCheckReady, authUsername, authPassword, apiCACert, instance, logLevel, labels, types
}

// ACME returns all ACME settings needed for certificate renewal.
func (c *Config) ACME() (domain string, email string, caURL string, agreeTOS bool) {
	return c.m.GetString("acme.domain"), c.m.GetString("acme.email"), c.m.GetString("acme.ca_url"), c.m.GetBool("acme.agree_tos")
}

// ClusterJoinTokenExpiry returns the cluster join token expiry.
func (c *Config) ClusterJoinTokenExpiry() string {
	return c.m.GetString("cluster.join_token_expiry")
}

// RemoteTokenExpiry returns the time after which a remote add token expires.
func (c *Config) RemoteTokenExpiry() string {
	return c.m.GetString("core.remote_token_expiry")
}

// AuthSecretExpiry returns the time after which an core secret is invalid.
func (c *Config) AuthSecretExpiry() string {
	return c.m.GetString("core.auth_secret_expiry")
}

// OIDCServer returns all the OpenID Connect settings needed to connect to a server.
func (c *Config) OIDCServer() (issuer string, clientID string, clientSecret string, scopes []string, audience string, groupsClaim string, deviceClientID string, emailVerificationClaim string) {
	// The default value of oidc.device.client.id is oidc.client.id.
	clientID = c.m.GetString("oidc.client.id")
	deviceClientID = c.m.GetString("oidc.device.client.id")
	if deviceClientID == "" {
		deviceClientID = clientID
	}

	return c.m.GetString("oidc.issuer"), clientID, c.m.GetString("oidc.client.secret"), strings.Fields(c.m.GetString("oidc.scopes")), c.m.GetString("oidc.audience"), c.m.GetString("oidc.groups.claim"), deviceClientID, c.m.GetString("oidc.email.verification_claim")
}

// OIDCDeviceClientID returns the raw value of "oidc.device.client.id".
// It is used to validate that unsetting "oidc.client.id" set will not leave the device client ID set.
func (c *Config) OIDCDeviceClientID() string {
	return c.m.GetString("oidc.device.client.id")
}

// OIDCSessionExpiry returns the expiry of an OIDC session. This is separate from OIDCServer as it is passed into the
// session manager via a function that gets the value as necessary, so we don't need to refresh the [oidc.Verifier] each
// time this changes.
func (c *Config) OIDCSessionExpiry() (expiry string) {
	return c.m.GetString("oidc.session.expiry")
}

// Dump current configuration keys and their values. Keys with values matching
// their defaults are omitted.
func (c *Config) Dump() map[string]string {
	return c.m.Dump()
}

// RedactedValue replaces the value of secret configuration keys in redacted output.
const RedactedValue = "[redacted]"

// SecretKeys lists the server configuration keys whose values are secrets.
var SecretKeys = []string{
	"loki.auth.password",
	"network.ovn.client_key",
	"oidc.client.secret",
}

// proxyKeys lists the server configuration keys holding proxy URLs, which may embed credentials.
var proxyKeys = []string{
	"core.proxy_http",
	"core.proxy_https",
}

// RedactSecrets replaces the values of any set secret keys in config with RedactedValue, and the password of
// any credentials embedded in proxy URLs.
func RedactSecrets(config map[string]string) {
	for _, key := range SecretKeys {
		_, ok := config[key]
		if ok {
			config[key] = RedactedValue
		}
	}

	for _, key := range proxyKeys {
		value, ok := config[key]
		if ok {
			config[key] = redactURLPassword(value)
		}
	}
}

// redactURLPassword replaces the password in the userinfo of a URL with RedactedValue.
// The scheme is optional, matching how proxy addresses are parsed.
func redactURLPassword(value string) string {
	authorityStart := 0
	_, rest, found := strings.Cut(value, "://")
	if found {
		authorityStart = len(value) - len(rest)
	}

	authority := value[authorityStart:]
	end := strings.IndexAny(authority, "/?#")
	if end >= 0 {
		authority = authority[:end]
	}

	userinfoEnd := strings.LastIndex(authority, "@")
	if userinfoEnd < 0 {
		return value
	}

	passwordStart := strings.Index(authority[:userinfoEnd], ":")
	if passwordStart < 0 {
		return value
	}

	return value[:authorityStart+passwordStart+1] + RedactedValue + value[authorityStart+userinfoEnd:]
}

// DumpPublic returns a map of publicly visible configuration keys and values ready to add to the public (or non-admin)
// API response.
func (c *Config) DumpPublic(trusted bool) map[string]any {
	conf := make(map[string]any, 4)
	issuer, _, _, _, audience, _, deviceClientID, _ := c.OIDCServer()
	if issuer != "" && deviceClientID != "" {
		conf["oidc.issuer"] = issuer
		conf["oidc.device.client.id"] = deviceClientID
		if audience != "" {
			conf["oidc.audience"] = audience
		}
	}

	userMicrocloud := c.m.GetString("user.microcloud")
	if userMicrocloud != "" {
		conf["user.microcloud"] = userMicrocloud
	}

	if trusted {
		clusterUUID := c.ClusterUUID()
		if clusterUUID != "" {
			conf["volatile.uuid"] = clusterUUID
		}
	}

	// Return nil if no public configuration.
	if len(conf) == 0 {
		return nil
	}

	return conf
}

// Replace the current configuration with the given values.
//
// Return what has actually changed.
func (c *Config) Replace(tx *db.ClusterTx, values map[string]string) (map[string]string, error) {
	return c.update(tx, values)
}

// Patch changes only the configuration keys in the given map.
//
// Return what has actually changed.
func (c *Config) Patch(tx *db.ClusterTx, patch map[string]string) (map[string]string, error) {
	values := c.Dump() // Use current values as defaults
	maps.Copy(values, patch)

	return c.update(tx, values)
}

func (c *Config) update(tx *db.ClusterTx, values map[string]string) (map[string]string, error) {
	changed, err := c.m.Change(values)
	if err != nil {
		return nil, err
	}

	err = tx.UpdateClusterConfig(changed)
	if err != nil {
		return nil, fmt.Errorf("cannot persist configuration changes: %w", err)
	}

	return changed, nil
}

// ConfigSchema defines available server configuration keys.
var ConfigSchema = config.Schema{
	Types: map[string]config.Key{
		// lxdmeta:generate(entities=server; group=acme; key=acme.ca_url)
		//
		// ---
		//  type: string
		//  scope: global
		//  defaultdesc: `https://acme-v02.api.letsencrypt.org/directory`
		//  shortdesc: URL to the directory resource of the ACME service
		"acme.ca_url": {Validator: validate.Optional(validate.IsHTTPSURL)},

		// lxdmeta:generate(entities=server; group=acme; key=acme.domain)
		//
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: Domain for which the certificate is issued
		"acme.domain": {},

		// lxdmeta:generate(entities=server; group=acme; key=acme.email)
		//
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: Email address used for the account registration
		"acme.email": {},

		// lxdmeta:generate(entities=server; group=acme; key=acme.agree_tos)
		//
		// ---
		//  type: bool
		//  scope: global
		//  defaultdesc: `false`
		//  shortdesc: Agree to ACME terms of service
		"acme.agree_tos": {Type: config.Bool, Default: "false"},

		// lxdmeta:generate(entities=server; group=miscellaneous; key=backups.compression_algorithm)
		// Possible values are `bzip2`, `gzip`, `lzma`, `xz`, or `none`.
		// ---
		//  type: string
		//  scope: global
		//  defaultdesc: `gzip`
		//  shortdesc: Compression algorithm to use for backups
		"backups.compression_algorithm": {Default: "gzip", Validator: validate.IsCompressionAlgorithm},

		// lxdmeta:generate(entities=server; group=cluster; key=cluster.offline_threshold)
		// Specify the number of seconds after which an unresponsive member is considered offline.
		// ---
		//  type: integer
		//  scope: global
		//  defaultdesc: `20`
		//  shortdesc: Threshold when an unresponsive member is considered offline
		"cluster.offline_threshold": {Type: config.Int64, Default: offlineThresholdDefault(), Validator: offlineThresholdValidator},
		// lxdmeta:generate(entities=server; group=cluster; key=cluster.images_minimal_replica)
		// Specify the minimal number of cluster members that keep a copy of a particular image.
		// Set this option to `1` for no replication, or to `-1` to replicate images on all members.
		// ---
		//  type: integer
		//  scope: global
		//  defaultdesc: `3`
		//  shortdesc: Number of cluster members that replicate an image
		"cluster.images_minimal_replica": {Type: config.Int64, Default: "3", Validator: imageMinimalReplicaValidator},

		// lxdmeta:generate(entities=server; group=cluster; key=cluster.join_token_expiry)
		//
		// ---
		//  type: string
		//  scope: global
		//  defaultdesc: `3H`
		//  shortdesc: Time after which a cluster join token expires
		"cluster.join_token_expiry": {Type: config.String, Default: "3H", Validator: expiryValidator},

		// lxdmeta:generate(entities=server; group=cluster; key=cluster.max_voters)
		// Specify the maximum number of cluster members that are assigned the database voter role.
		// This must be an odd number >= `3`.
		// ---
		//  type: integer
		//  scope: global
		//  defaultdesc: `3`
		//  shortdesc: Number of database voter members
		"cluster.max_voters": {Type: config.Int64, Default: "3", Validator: maxVotersValidator},

		// lxdmeta:generate(entities=server; group=cluster; key=cluster.max_standby)
		// Specify the maximum number of cluster members that are assigned the database stand-by role.
		// This must be a number between `0` and `5`.
		// ---
		//  type: integer
		//  scope: global
		//  defaultdesc: `2`
		//  shortdesc: Number of database stand-by members
		"cluster.max_standby": {Type: config.Int64, Default: "2", Validator: maxStandByValidator},

		// lxdmeta:generate(entities=server; group=core; key=core.metrics_authentication)
		//
		// ---
		//  type: bool
		//  scope: global
		//  defaultdesc: `true`
		//  shortdesc: Whether to enforce authentication on the metrics endpoint
		"core.metrics_authentication": {Type: config.Bool, Default: "true"},

		// lxdmeta:generate(entities=server; group=core; key=core.bgp_asn)
		//
		// ---
		//  type: string
		//  scope: global
		//  defaultdesc: `0`
		//  shortdesc: BGP Autonomous System Number for the local server
		"core.bgp_asn": {Type: config.Int64, Default: "0", Validator: validate.Optional(validate.IsInRange(0, 4294967294))},

		// lxdmeta:generate(entities=server; group=core; key=core.https_allowed_headers)
		//
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: `Access-Control-Allow-Headers` HTTP header value
		"core.https_allowed_headers": {},

		// lxdmeta:generate(entities=server; group=core; key=core.https_allowed_methods)
		//
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: `Access-Control-Allow-Methods` HTTP header value
		"core.https_allowed_methods": {},

		// lxdmeta:generate(entities=server; group=core; key=core.https_allowed_origin)
		//
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: `Access-Control-Allow-Origin` HTTP header value
		"core.https_allowed_origin": {},

		// lxdmeta:generate(entities=server; group=core; key=core.https_allowed_credentials)
		// If enabled, the `Access-Control-Allow-Credentials` HTTP header value is set to `true`.
		// ---
		//  type: bool
		//  scope: global
		//  defaultdesc: `false`
		//  shortdesc: Whether to set `Access-Control-Allow-Credentials`
		"core.https_allowed_credentials": {Type: config.Bool, Default: "false"},

		// lxdmeta:generate(entities=server; group=core; key=core.https_trusted_proxy)
		// Specify a comma-separated list of IP addresses of trusted servers that provide the client's address through the PROXY protocol connection header.
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: Trusted servers to provide the client's address via the PROXY protocol
		"core.https_trusted_proxy": {},

		// lxdmeta:generate(entities=server; group=core; key=core.proxy_http)
		// If this option is not specified, LXD falls back to the `HTTP_PROXY` environment variable (if set).
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: HTTP proxy to use
		"core.proxy_http": {},

		// lxdmeta:generate(entities=server; group=core; key=core.proxy_https)
		// If this option is not specified, LXD falls back to the `HTTPS_PROXY` environment variable (if set).
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: HTTPS proxy to use
		"core.proxy_https": {},

		// lxdmeta:generate(entities=server; group=core; key=core.proxy_ignore_hosts)
		// Specify this option in a similar format to `NO_PROXY` (for example, `1.2.3.4,1.2.3.5`)
		//
		// If this option is not specified, LXD falls back to the `NO_PROXY` environment variable (if set).
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: Hosts that don't need the proxy
		"core.proxy_ignore_hosts": {},

		// lxdmeta:generate(entities=server; group=core; key=core.remote_token_expiry)
		//
		// ---
		//  type: string
		//  scope: global
		//  defaultdesc: `15d`
		//  shortdesc: Time after which a remote add token expires
		"core.remote_token_expiry": {Type: config.String, Default: "15d", Validator: expiryValidator},

		// lxdmeta:generate(entities=server; group=core; key=core.shutdown_timeout)
		// Specify the number of minutes to wait for running operations to complete before the LXD server shuts down.
		// ---
		//  type: integer
		//  scope: global
		//  defaultdesc: `5`
		//  shortdesc: How long to wait before shutdown
		"core.shutdown_timeout": {Type: config.Int64, Default: "5"},

		// lxdmeta:generate(entities=server; group=core; key=core.trust_ca_certificates)
		//
		// ---
		//  type: bool
		//  scope: global
		//  defaultdesc: `false`
		//  shortdesc: Whether to automatically trust clients signed by the CA
		"core.trust_ca_certificates": {Type: config.Bool, Default: "false"},

		// lxdmeta:generate(entities=server; group=core; key=core.auth_secret_expiry)
		// The secret is used for various cryptographic purposes, such as cookie encryption.
		// When a given secret is older than the configured expiry, a new secret is generated.
		//
		// This configuration option accepts multiple space-separated values of the form `[0-9]+(S|M|H|d|w|m|y)`,
		// where `S` is seconds, `M` is minutes, `H` is hours, `d` is days, `w` is weeks, `m` is months, and `y` is years.
		// For example, `1d 3H` is 1 day and 3 hours.
		//
		// The default value is `1m` (1 month).
		// The minimum value is `1d` (1 day).
		// ---
		//  type: string
		//  scope: global
		//  defaultdesc: `1m`
		//  shortdesc: How long to use a given cluster secret
		"core.auth_secret_expiry": {Type: config.String, Default: "1m", Validator: func(s string) error {
			now := time.Now().UTC()
			exp, err := shared.GetExpiry(now, s)
			if err != nil {
				return err
			}

			if exp.Sub(now) < 24*time.Hour {
				return errors.New("Auth secret expiry cannot be set to less than one day")
			}

			return nil
		}},

		// lxdmeta:generate(entities=server; group=images; key=images.auto_update_cached)
		//
		// ---
		//  type: bool
		//  scope: global
		//  defaultdesc: `true`
		//  shortdesc: Whether to automatically update cached images
		"images.auto_update_cached": {Type: config.Bool, Default: "true"},

		// lxdmeta:generate(entities=server; group=images; key=images.auto_update_interval)
		// Specify the interval in hours.
		// To disable looking for updates to cached images, set this option to `0`.
		// ---
		//  type: integer
		//  scope: global
		//  defaultdesc: `6`
		//  shortdesc: Interval at which to look for updates to cached images
		"images.auto_update_interval": {Type: config.Int64, Default: "6"},

		// lxdmeta:generate(entities=server; group=images; key=images.compression_algorithm)
		// Possible values are `bzip2`, `gzip`, `lzma`, `xz`, or `none`.
		// ---
		//  type: string
		//  scope: global
		//  defaultdesc: `gzip`
		//  shortdesc: Compression algorithm to use for new images
		"images.compression_algorithm": {Default: "gzip", Validator: validate.IsCompressionAlgorithm},

		// lxdmeta:generate(entities=server; group=images; key=images.default_architecture)
		//
		// ---
		//  type: string
		//  shortdesc: Default architecture to use in a mixed-architecture cluster
		"images.default_architecture": {Validator: validate.Optional(validate.IsArchitecture)},

		// lxdmeta:generate(entities=server; group=images; key=images.remote_cache_expiry)
		// Specify the number of days after which the unused cached image expires.
		// ---
		//  type: integer
		//  scope: global
		//  defaultdesc: `10`
		//  shortdesc: When an unused cached remote image is flushed
		"images.remote_cache_expiry": {Type: config.Int64, Default: "10"},

		// lxdmeta:generate(entities=server; group=miscellaneous; key=instances.nic.host_name)
		// Possible values are `random` and `mac`.
		//
		// If set to `random`, use the random host interface name as the host name.
		// If set to `mac`, generate a host name in the form `lxd<mac_address>` (MAC without leading two digits).
		// ---
		//  type: string
		//  scope: global
		//  defaultdesc: `random`
		//  shortdesc: How to set the host name for a NIC
		"instances.nic.host_name": {Validator: validate.Optional(validate.IsOneOf("random", "mac"))},

		// lxdmeta:generate(entities=server; group=miscellaneous; key=instances.migration.stateful)
		// You can override this setting for relevant instances, either in the instance-specific configuration or through a profile.
		// ---
		//  type: bool
		//  scope: global
		//  defaultdesc: `false`
		//  shortdesc: Whether to set `migration.stateful` to `true` for the instances
		"instances.migration.stateful": {Type: config.Bool, Default: "false"},

		// lxdmeta:generate(entities=server; group=miscellaneous; key=user.*)
		//
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: User-provided free-form key/value pairs

		// TODO: Remove after sunset period
		// lxdmeta:generate(entities=server; group=miscellaneous; key=user.instances.placement.scriptlet)
		// Stores the migrated value from the deprecated `instances.placement.scriptlet` configuration key. LXD ignores this key; changing it has no effect. It exists only to preserve previously stored data and may be removed in a future release.
		//
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: Legacy storage for `instances.placement.scriptlet` (no effect)

		// lxdmeta:generate(entities=server; group=loki; key=loki.auth.username)
		//
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: User name used for Loki authentication
		"loki.auth.username": {},

		// lxdmeta:generate(entities=server; group=loki; key=loki.auth.password)
		//
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: Password used for Loki authentication
		"loki.auth.password": {},

		// lxdmeta:generate(entities=server; group=loki; key=loki.api.ca_cert)
		//
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: CA certificate for the Loki server
		"loki.api.ca_cert": {},

		// lxdmeta:generate(entities=server; group=loki; key=loki.api.url)
		// Specify the protocol, name or IP and port. For example `https://loki.example.com:3100`. LXD will automatically add the `/loki/api/v1/push` suffix so there's no need to add it here.
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: URL to the Loki server
		"loki.api.url": {},

		// lxdmeta:generate(entities=server; group=loki; key=loki.api.check_ready)
		// Specify whether to check if the Loki server is ready before sending logs. Disabling it may be necessary for endpoints that don't expose Loki readiness checks.
		// ---
		//  type: bool
		//  scope: global
		//  defaultdesc: `true`
		//  shortdesc: Loki server readiness check
		"loki.api.check_ready": {Type: config.Bool, Default: "true"},

		// lxdmeta:generate(entities=server; group=loki; key=loki.instance)
		// This allows replacing the default instance value (server host name) by a more relevant value like a cluster identifier.
		// ---
		//  type: string
		//  scope: global
		//  defaultdesc: Local server host name or cluster member name
		//  shortdesc: Name to use as the instance field in Loki events.
		"loki.instance": {},

		// lxdmeta:generate(entities=server; group=loki; key=loki.labels)
		// Specify a comma-separated list of values that should be used as labels for a Loki log entry.
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: Labels for a Loki log entry
		"loki.labels": {},
		// lxdmeta:generate(entities=server; group=loki; key=loki.loglevel)
		//
		// ---
		//  type: string
		//  scope: global
		//  defaultdesc: `info`
		//  shortdesc: Minimum log level to send to the Loki server
		"loki.loglevel": {Validator: logLevelValidator, Default: logrus.InfoLevel.String()},

		// lxdmeta:generate(entities=server; group=loki; key=loki.types)
		// Specify a comma-separated list of events to send to the Loki server.
		// The events can be any combination of `lifecycle`, `logging`, `ovn`, and `security`.
		// ---
		//  type: string
		//  scope: global
		//  defaultdesc: `lifecycle,logging`
		//  shortdesc: Events to send to the Loki server
		"loki.types": {Validator: validate.Optional(validate.IsListOf(validate.IsOneOf(
			api.EventTypeLifecycle, api.EventTypeLogging, api.EventTypeOVN, api.EventTypeSecurity,
		))), Default: "lifecycle,logging"},

		// lxdmeta:generate(entities=server; group=oidc; key=oidc.client.id)
		//
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: OpenID Connect client ID
		"oidc.client.id": {},

		// lxdmeta:generate(entities=server; group=oidc; key=oidc.client.secret)
		//
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: OpenID Connect client secret
		"oidc.client.secret": {},

		// lxdmeta:generate(entities=server; group=oidc; key=oidc.issuer)
		// This value cannot be changed while OIDC identities exist.
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: OpenID Connect Discovery URL for the provider
		"oidc.issuer": {},

		// lxdmeta:generate(entities=server; group=oidc; key=oidc.audience)
		// This value is required by some providers.
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: Expected audience value for the application
		"oidc.audience": {},

		// lxdmeta:generate(entities=server; group=oidc; key=oidc.scopes)
		// A list of OpenID Connect scopes to request from the identity provider.
		// This must include the `openid` and `email` scopes.
		// The remaining optional scopes are `offline_access` and `profile`.
		// If you remove the `offline_access` scope, users might be required to log in more frequently.
		// If you remove the `profile` scope, user information may not be displayed in LXD UI (or in `lxc auth identity` commands).
		// You may add additional scopes if this is required by your identity provider, or if necessary for configuration of {ref}`identity provider groups <identity-provider-groups>`.
		// ---
		//  type: space-delimited string
		//  scope: global
		//  defaultdesc: `openid email offline_access profile`
		//  shortdesc: Space-separated list of OpenID Connect scopes
		"oidc.scopes": {
			Default: strings.Join([]string{oidc.ScopeOpenID, oidc.ScopeEmail, oidc.ScopeOfflineAccess, oidc.ScopeProfile}, " "),
			Validator: validate.Optional(func(value string) error {
				scopes := strings.Fields(value)
				if !slices.Contains(scopes, oidc.ScopeOpenID) || !slices.Contains(scopes, oidc.ScopeEmail) {
					return fmt.Errorf("oidc.scopes requires the %q and %q OpenID Connect scopes", oidc.ScopeOpenID, oidc.ScopeEmail)
				}

				return nil
			}),
		},

		// lxdmeta:generate(entities=server; group=oidc; key=oidc.groups.claim)
		// Specify a custom token claim to denote groups defined at the identity provider.
		// The contents of this claim can be mapped to LXD groups for managing access control.
		// The value of the claim is expected to be a JSON string array.
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: A claim used for mapping identity provider groups to LXD groups.
		"oidc.groups.claim": {},

		// lxdmeta:generate(entities=server; group=oidc; key=oidc.session.expiry)
		// The duration of an OIDC session.
		//
		// This configuration option accepts multiple space-separated values of the form `[0-9]+(S|M|H|d|w|m|y)`,
		// where `S` is seconds, `M` is minutes, `H` is hours, `d` is days, `w` is weeks, `m` is months, and `y` is years.
		// For example, `1d 3H` is 1 day and 3 hours.
		//
		// The default value is `1w` (1 week).
		// The minimum value is `1H` (1 hour).
		// ---
		//  type: string
		//  scope: global
		//  defaultdesc: `1w`
		//  shortdesc: The duration of an OIDC session
		"oidc.session.expiry": {Default: "1w", Validator: func(s string) error {
			now := time.Now().UTC()
			exp, err := shared.GetExpiry(now, s)
			if err != nil {
				return err
			}

			if exp.Sub(now) < time.Hour {
				return errors.New("OIDC session expiry cannot be set to less than one hour")
			}

			return nil
		}},

		// lxdmeta:generate(entities=server; group=oidc; key=oidc.device.client.id)
		// The OIDC client ID used by the LXD CLI. This configuration value overrides the client ID that is made public
		// to the LXD CLI.
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: OpenID Connect client ID (CLI)
		//  defaultdesc: The value of `oidc.client.id` if set.
		"oidc.device.client.id": {},

		// lxdmeta:generate(entities=server; group=oidc; key=oidc.email.verification_claim)
		// The claim used to check that the email of the authenticating identity has been verified.
		// LXD will assert that the value associated with this claim is `true`, or a string value that is a case-insensitive match for one of `true`, `yes`, `on`, or `1`.
		//
		// The default value is `email_verified`, or `xms_edov` if using Microsoft Entra ID.
		//
		// Some identity providers do not set a claim that corresponds to email verification (or intentionally set `email_verified` to false).
		// Verification of this claim can be disabled by setting the value to `none`.
		// This has security implications.
		// An attacker may spoof an email address to attempt to authenticate to the cluster.
		// If this happens, and an existing user exists with the same email address, the login is rejected.
		// If there are no existing identities with the spoofed email address, the login would be allowed, and login attempts from the email owner would be rejected.
		// You should not skip verification unless you have reviewed the email verification behavior of your configured identity provider and understand the implications.
		//
		// Changing this value from `none` to any other value revokes all OIDC sessions.
		//
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: Claim to inspect for email verification.
		//  defaultdesc: `email_verified` (or `xms_edov` for Microsoft Entra ID).
		"oidc.email.verification_claim": {},

		// OVN networking global keys.

		// lxdmeta:generate(entities=server; group=miscellaneous; key=network.ovn.integration_bridge)
		//
		// ---
		//  type: string
		//  scope: global
		//  defaultdesc: `br-int`
		//  shortdesc: OVS integration bridge to use for OVN networks
		"network.ovn.integration_bridge": {Default: "br-int"},
		// lxdmeta:generate(entities=server; group=miscellaneous; key=network.ovn.northbound_connection)
		// Specify a connection string for OVN Northbound database.
		// If value is not specified, LXD will determine the connection string based on the environment.
		// LXD snap will use the MicroOVN environment settings if connected to MicroOVN snap.
		// Otherwise, LXD will use `unix:/var/run/ovn/ovnnb_db.sock` as the connection string.
		// ---
		//  type: string
		//  scope: global
		//  defaultdesc: `unix:/var/run/ovn/ovnnb_db.sock` or MicroOVN configuration
		//  shortdesc: OVN northbound database connection string (default determined by environment)
		"network.ovn.northbound_connection": {Default: ""},

		// lxdmeta:generate(entities=server; group=miscellaneous; key=network.ovn.ca_cert)
		//
		// ---
		//  type: string
		//  scope: global
		//  defaultdesc: Content of `/etc/ovn/ovn-central.crt` if present
		//  shortdesc: OVN SSL certificate authority
		"network.ovn.ca_cert": {Default: ""},

		// lxdmeta:generate(entities=server; group=miscellaneous; key=network.ovn.client_cert)
		//
		// ---
		//  type: string
		//  scope: global
		//  defaultdesc: Content of `/etc/ovn/cert_host` if present
		//  shortdesc: OVN SSL client certificate
		"network.ovn.client_cert": {Default: ""},

		// lxdmeta:generate(entities=server; group=miscellaneous; key=network.ovn.client_key)
		//
		// ---
		//  type: string
		//  scope: global
		//  defaultdesc: Content of `/etc/ovn/key_host` if present
		//  shortdesc: OVN SSL client key
		"network.ovn.client_key": {Default: ""},

		// lxdmeta:generate(entities=server; group=miscellaneous; key=volatile.uuid)
		// This UUID is used as a stable identifier for the cluster. It cannot be changed.
		// ---
		//  type: string
		//  scope: global
		//  shortdesc: A random v7 UUID
		"volatile.uuid": {},
	},
}

func expiryValidator(value string) error {
	_, err := shared.GetExpiry(time.Time{}, value)
	if err != nil {
		return err
	}

	return nil
}

func logLevelValidator(value string) error {
	if value == "" {
		return nil
	}

	_, err := logrus.ParseLevel(value)
	if err != nil {
		return err
	}

	return nil
}

func offlineThresholdDefault() string {
	return strconv.Itoa(db.DefaultOfflineThreshold)
}

func offlineThresholdValidator(value string) error {
	minThreshold := 10

	// Ensure that the given value is greater than the heartbeat interval,
	// which is the lower bound granularity of the offline check.
	threshold, err := strconv.Atoi(value)
	if err != nil {
		return errors.New("Offline threshold is not a number")
	}

	if threshold <= minThreshold {
		return fmt.Errorf("Value must be greater than %d", minThreshold)
	}

	return nil
}

func imageMinimalReplicaValidator(value string) error {
	count, err := strconv.Atoi(value)
	if err != nil {
		return errors.New("Minimal image replica count is not a number")
	}

	if count < 1 && count != -1 {
		return errors.New("Invalid value for image replica count")
	}

	return nil
}

func maxVotersValidator(value string) error {
	n, err := strconv.Atoi(value)
	if err != nil {
		return errors.New("Value is not a number")
	}

	if n < 3 || n%2 != 1 {
		return errors.New("Value must be an odd number equal to or higher than 3")
	}

	return nil
}

func maxStandByValidator(value string) error {
	n, err := strconv.Atoi(value)
	if err != nil {
		return errors.New("Value is not a number")
	}

	if n < 0 || n > 5 {
		return errors.New("Value must be between 0 and 5")
	}

	return nil
}
