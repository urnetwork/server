package oauth

// Client registration: client id metadata documents, dynamic registration, and
// pre-registered clients.
//
// CIMD is the mechanism the spec prefers and the one that makes a public
// authorization server workable: the client id IS an https url, and the
// metadata is fetched from it. That means this server fetches an arbitrary
// caller-supplied url, so the fetch is hardened the same way the mcp fetch tool
// is -- private, loopback, and link-local targets refused, redirects and body
// size bounded, and the result cached so a client id is not refetched on every
// authorization.
//
// Dynamic registration is supported for backwards compatibility and is
// deprecated by the spec.

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/urnetwork/server/v2026"
)

var (
	ErrUnknownClient     = errors.New("unknown client")
	ErrInvalidRedirect   = errors.New("invalid redirect_uri")
	ErrInvalidClientMeta = errors.New("invalid client metadata")
)

const (
	ClientTypeCimd          = "cimd"
	ClientTypeDynamic       = "dynamic"
	ClientTypePreregistered = "preregistered"

	ApplicationTypeWeb    = "web"
	ApplicationTypeNative = "native"
)

const (
	// a cimd document is re-fetched after this, so a client can rotate its
	// redirect uris without us pinning a stale copy forever
	cimdCacheDuration = 6 * time.Hour
	cimdFetchTimeout  = 10 * time.Second
	cimdMaxBodyBytes  = 256 * 1024
	cimdMaxRedirects  = 3
)

// The widths of the oauth_client columns (db_migrations.go), in characters.
// Metadata that does not fit is refused as the client's mistake: postgres
// would refuse the row, and the request would fail as a server error.
const (
	maxClientIdLength        = 1024
	maxClientNameLength      = 256
	maxClientUriLength       = 1024
	maxApplicationTypeLength = 16
	maxScopeLength           = 1024
	// oauth_authorization_code.redirect_uri
	maxRedirectUriLength = 1024
)

// Reports whether a value can be stored in, or compared with, a postgres text
// column of the width: valid utf-8 with no NUL, which postgres text cannot
// hold, and no more characters than the width.
func storableText(value string, maxLength int) bool {
	return utf8.ValidString(value) &&
		!strings.ContainsRune(value, 0) &&
		utf8.RuneCountInString(value) <= maxLength
}

// Refuses a client whose metadata its oauth_client row cannot hold.
func checkClientStorable(client *Client) error {
	for _, field := range []struct {
		name      string
		value     string
		maxLength int
	}{
		{"client_id", client.ClientId, maxClientIdLength},
		{"client_name", client.ClientName, maxClientNameLength},
		{"client_uri", client.ClientUri, maxClientUriLength},
		{"logo_uri", client.LogoUri, maxClientUriLength},
		{"application_type", client.ApplicationType, maxApplicationTypeLength},
		{"scope", FormatScope(client.Scopes), maxScopeLength},
	} {
		if !storableText(field.value, field.maxLength) {
			return fmt.Errorf("%w: %s is too long or holds a character that cannot be stored", ErrInvalidClientMeta, field.name)
		}
	}
	return nil
}

// Allows the integration tests to point a client id at a loopback document.
// Production leaves this false; see the ssrf note in the file header.
var cimdAllowPrivateTargets = false

// Lets the tests trust their own https document server. Production leaves this
// nil, which verifies a document host against the system roots.
var cimdTlsClientConfig *tls.Config

// The resolver the document fetch looks up and dials a host's addresses with.
// Production leaves the default; a test answers from its own dns server.
var cimdResolver = net.DefaultResolver

type Client struct {
	ClientId        string
	ClientType      string
	ClientName      string
	ClientUri       string
	LogoUri         string
	ApplicationType string
	RedirectUris    []string
	Scopes          []string
	// the sha-256 hash of a confidential client's secret; nil for a public
	// client (client_auth.go)
	SecretHash []byte
}

// A confidential client authenticates at the token endpoint with a secret.
func (self *Client) Confidential() bool {
	return 0 < len(self.SecretHash)
}

// The scope a request without one is granted (rfc 6749 3.3): what the client
// registered, else the mcp resource's scopes, with a refresh token.
func (self *Client) DefaultScopes() []string {
	if scopes := FilterSupportedScopes(self.Scopes); 0 < len(scopes) {
		return scopes
	}
	return append(McpResourceScopes(), ScopeOfflineAccess)
}

// The token endpoint auth method the client registered.
func (self *Client) TokenEndpointAuthMethod() string {
	if self.Confidential() {
		return TokenEndpointAuthSecretBasic
	}
	return TokenEndpointAuthNone
}

// Reports whether a redirect uri was registered by this client, and is one this
// server sends a user agent to (redirect_uri.go). A client registered before
// those rules keeps the uris it registered, so they are applied on every use.
//
// Compared exactly, per oauth 2.1: no prefix or wildcard matching, because a
// loose match is how an open redirector turns into token exfiltration. Native
// clients are the one relaxation -- a loopback redirect may vary its port,
// which rfc 8252 requires the server to allow since the client cannot reserve
// one in advance.
func (self *Client) ValidRedirectUri(redirectUri string) bool {
	if checkRedirectUri(redirectUri, self.ApplicationType) != nil {
		return false
	}

	for _, registered := range self.RedirectUris {
		if registered == redirectUri {
			return true
		}
	}

	if self.ApplicationType == ApplicationTypeNative {
		for _, registered := range self.RedirectUris {
			if loopbackRedirectMatch(registered, redirectUri) {
				return true
			}
		}
	}

	return false
}

// rfc 8252 section 7.3: for a loopback redirect, everything but the port must
// match.
func loopbackRedirectMatch(registered string, redirectUri string) bool {
	registeredUrl, err := url.Parse(registered)
	if err != nil {
		return false
	}
	redirectUrl, err := url.Parse(redirectUri)
	if err != nil {
		return false
	}

	if registeredUrl.Scheme != "http" || redirectUrl.Scheme != "http" {
		return false
	}
	if !isLoopbackHost(registeredUrl.Hostname()) || !isLoopbackHost(redirectUrl.Hostname()) {
		return false
	}
	return registeredUrl.Hostname() == redirectUrl.Hostname() &&
		registeredUrl.Path == redirectUrl.Path
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return addr.IsLoopback()
}

// Resolves a client id to a client. An https client id is a client id metadata
// document url and is fetched (or served from the cached row); anything else
// must already be registered.
func GetClient(ctx context.Context, clientId string) (*Client, error) {
	// no client holds an id its row could not: one postgres cannot compare
	// with a stored id (a NUL, invalid utf-8) is the client's mistake, not a
	// failed query
	if !storableText(clientId, maxClientIdLength) {
		return nil, fmt.Errorf("%w: the client_id cannot be stored", ErrUnknownClient)
	}
	if isCimdClientId(clientId) {
		return getCimdClient(ctx, clientId)
	}

	client := loadClient(ctx, clientId)
	if client == nil {
		return nil, ErrUnknownClient
	}
	return client, nil
}

// A client id metadata document id is an https url, which is what
// distinguishes it from an opaque registered id.
func isCimdClientId(clientId string) bool {
	clientUrl, err := url.Parse(clientId)
	if err != nil {
		return false
	}
	return clientUrl.Scheme == "https" && clientUrl.Host != ""
}

func getCimdClient(ctx context.Context, clientId string) (*Client, error) {
	// a cached document that has not gone stale
	if client := loadClient(ctx, clientId); client != nil && client.ClientType == ClientTypeCimd {
		if !cimdExpired(ctx, clientId) {
			return client, nil
		}
	}

	client, err := fetchCimdDocument(ctx, clientId)
	if err != nil {
		// fall back to a stale cached copy rather than failing an
		// authorization because the client's document host is briefly down,
		// or the caller is over its fetch limit
		if cached := loadClient(ctx, clientId); cached != nil && cached.ClientType == ClientTypeCimd {
			return cached, nil
		}
		return nil, err
	}

	saveClient(ctx, client, server.NowUtc().Add(cimdCacheDuration))
	return client, nil
}

// The subset of rfc 7591 client metadata this server uses.
type clientMetadataDocument struct {
	ClientId        string   `json:"client_id"`
	ClientName      string   `json:"client_name"`
	ClientUri       string   `json:"client_uri"`
	LogoUri         string   `json:"logo_uri"`
	ApplicationType string   `json:"application_type"`
	RedirectUris    []string `json:"redirect_uris"`
	Scope           string   `json:"scope"`
	GrantTypes      []string `json:"grant_types"`
	// rfc 7591: none (the default), client_secret_basic or
	// client_secret_post. Only a registered client may be confidential: a cimd
	// document is public by construction.
	TokenEndpointAuthMethod string `json:"token_endpoint_auth_method"`
}

func fetchCimdDocument(ctx context.Context, clientId string) (*Client, error) {
	documentUrl, err := url.Parse(clientId)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidClientMeta, err)
	}
	if err := validateCimdUrl(documentUrl); err != nil {
		return nil, err
	}
	// a fetch is metered against the caller that caused it (rate_limit.go)
	if !allowCimdFetch(ctx) {
		return nil, ErrCimdFetchLimited
	}

	fetchCtx, cancel := context.WithTimeout(ctx, cimdFetchTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, clientId, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json")

	response, err := cimdHttpClient().Do(request)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidClientMeta, err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d", ErrInvalidClientMeta, response.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, cimdMaxBodyBytes+1))
	if err != nil {
		// the document host broke off the body, as much the client's
		// document failing as a refused connection above
		return nil, fmt.Errorf("%w: %s", ErrInvalidClientMeta, err)
	}
	if cimdMaxBodyBytes < len(body) {
		return nil, fmt.Errorf("%w: document too large", ErrInvalidClientMeta)
	}

	var document clientMetadataDocument
	if err := json.Unmarshal(body, &document); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidClientMeta, err)
	}

	// the document must claim the id it was fetched from, or one client could
	// publish a document impersonating another
	if document.ClientId != clientId {
		return nil, fmt.Errorf("%w: client_id does not match the document url", ErrInvalidClientMeta)
	}
	if len(document.RedirectUris) == 0 {
		return nil, fmt.Errorf("%w: no redirect_uris", ErrInvalidClientMeta)
	}

	applicationType := document.ApplicationType
	if applicationType == "" {
		applicationType = inferApplicationType(document.RedirectUris)
	}

	if err := validateRedirectUris(document.RedirectUris, applicationType); err != nil {
		return nil, err
	}

	client := &Client{
		ClientId:        clientId,
		ClientType:      ClientTypeCimd,
		ClientName:      document.ClientName,
		ClientUri:       document.ClientUri,
		LogoUri:         document.LogoUri,
		ApplicationType: applicationType,
		RedirectUris:    document.RedirectUris,
		Scopes:          ParseScope(document.Scope),
	}
	if err := checkClientStorable(client); err != nil {
		return nil, err
	}
	// a document names its client as it likes (client_trust.go)
	if err := checkClientName(client); err != nil {
		return nil, err
	}
	return client, nil
}

// Registers a client dynamically (rfc 7591). Deprecated by the spec in favor
// of cimd, kept for clients that do not support it.
//
// A confidential client gets a secret, returned here once and never again.
func RegisterClient(ctx context.Context, document *clientMetadataDocument) (client *Client, secret string, err error) {
	if len(document.RedirectUris) == 0 {
		return nil, "", fmt.Errorf("%w: no redirect_uris", ErrInvalidClientMeta)
	}

	applicationType := document.ApplicationType
	if applicationType == "" {
		applicationType = inferApplicationType(document.RedirectUris)
	}

	if err := validateRedirectUris(document.RedirectUris, applicationType); err != nil {
		return nil, "", err
	}

	var secretHash []byte
	switch document.TokenEndpointAuthMethod {
	case "", TokenEndpointAuthNone:
	case TokenEndpointAuthSecretBasic, TokenEndpointAuthSecretPost:
		// a native app cannot keep a secret (rfc 8252 8.5)
		if applicationType != ApplicationTypeWeb {
			return nil, "", fmt.Errorf("%w: a native client cannot be confidential", ErrInvalidClientMeta)
		}
		secret, err = newOpaqueToken()
		if err != nil {
			return nil, "", err
		}
		secretHash = tokenHash(secret)
	default:
		return nil, "", fmt.Errorf("%w: unsupported token_endpoint_auth_method", ErrInvalidClientMeta)
	}

	client = &Client{
		// opaque: a dynamically registered id must not be confusable with a
		// cimd url
		ClientId:        fmt.Sprintf("urn_client_%s", server.NewId()),
		ClientType:      ClientTypeDynamic,
		ClientName:      document.ClientName,
		ClientUri:       document.ClientUri,
		LogoUri:         document.LogoUri,
		ApplicationType: applicationType,
		RedirectUris:    document.RedirectUris,
		Scopes:          ParseScope(document.Scope),
		SecretHash:      secretHash,
	}
	if err := checkClientStorable(client); err != nil {
		return nil, "", err
	}
	// open registration: anyone may send any name (client_trust.go)
	if err := checkClientName(client); err != nil {
		return nil, "", err
	}

	saveClient(ctx, client, time.Time{})
	return client, secret, nil
}

// A native client may register a loopback redirect or a private-use scheme; a
// web client must use https (redirect_uri.go). This is what lets claude desktop
// and the cli work without allowing a web client to redirect a code to
// localhost.
func validateRedirectUris(redirectUris []string, applicationType string) error {
	for _, redirectUri := range redirectUris {
		if err := checkRedirectUri(redirectUri, applicationType); err != nil {
			return err
		}
	}
	return nil
}

func inferApplicationType(redirectUris []string) string {
	for _, redirectUri := range redirectUris {
		redirectUrl, err := url.Parse(redirectUri)
		if err != nil {
			continue
		}
		if redirectUrl.Scheme != "https" {
			return ApplicationTypeNative
		}
	}
	return ApplicationTypeWeb
}

// The client id is supplied by the caller, so fetching it is an ssrf vector in
// the authorization server. Refuse anything that is not a public https target.
func validateCimdUrl(documentUrl *url.URL) error {
	if documentUrl.Scheme != "https" {
		return fmt.Errorf("%w: client_id must be https", ErrInvalidClientMeta)
	}
	if documentUrl.Fragment != "" {
		return fmt.Errorf("%w: client_id must not have a fragment", ErrInvalidClientMeta)
	}

	if cimdAllowPrivateTargets {
		return nil
	}

	host := documentUrl.Hostname()
	if isLoopbackHost(host) {
		return fmt.Errorf("%w: refusing a loopback client_id", ErrInvalidClientMeta)
	}
	// a hostname is resolved by the dialer below, which re-checks the address
	if addr, err := netip.ParseAddr(host); err == nil {
		if !cimdTarget(addr, documentUrl.Port()) {
			return fmt.Errorf("%w: refusing a private client_id", ErrInvalidClientMeta)
		}
	}

	return nil
}

// Whether an address is this host's own or its site's; replaced in tests.
var cimdOwnNetworkAddr = server.IsOwnNetworkAddr

// Reports whether a client id metadata document may be fetched from an address
// and port. The hosts beside this one have public ipv6 addresses, on which
// they serve each other and not the internet, so of our own site only the
// https port is a target: our public names answer there, for everyone. A port
// is empty where the url names none.
func cimdTarget(addr netip.Addr, port string) bool {
	if !publicAddr(addr) {
		return false
	}
	if port == "" || port == "443" {
		return true
	}
	own, err := cimdOwnNetworkAddr(addr)
	return err == nil && !own
}

// Reports whether an address is a public internet host a client id metadata
// document may be fetched from. An ipv4-mapped address is judged as the ipv4
// address it carries.
func publicAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	// global unicast leaves out loopback, link-local, multicast, unspecified
	// and the ipv4 broadcast address
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return false
	}
	for _, prefix := range nonPublicPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// Global unicast ranges that are not public internet hosts (the iana
// special-purpose registries), or that carry an ipv4 address a host
// translates or tunnels to. The documentation ranges are left out: nothing is
// reached at one.
var nonPublicPrefixes = []netip.Prefix{
	// "this network"
	netip.MustParsePrefix("0.0.0.0/8"),
	// shared address space: carrier-grade nat, and the overlay networks that
	// number hosts from it
	netip.MustParsePrefix("100.64.0.0/10"),
	// ietf protocol assignments
	netip.MustParsePrefix("192.0.0.0/24"),
	// benchmarking
	netip.MustParsePrefix("198.18.0.0/15"),
	// reserved
	netip.MustParsePrefix("240.0.0.0/4"),
	// ipv4-compatible (deprecated): carries an ipv4 address
	netip.MustParsePrefix("::/96"),
	// nat64, well-known and local-use: carries an ipv4 address
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	// discard-only
	netip.MustParsePrefix("100::/64"),
	// ietf protocol assignments, teredo among them
	netip.MustParsePrefix("2001::/23"),
	// 6to4: carries an ipv4 address
	netip.MustParsePrefix("2002::/16"),
	// site-local (deprecated)
	netip.MustParsePrefix("fec0::/10"),
}

// The fetch's connections are checked at the address each one is made to,
// after the dialer has resolved the name: a check of an earlier lookup of the
// name would pass a host whose next answer is private (dns rebinding). An
// earlier lookup still refuses, with its reason, a host that names any
// private address.
func cimdHttpClient() *http.Client {
	dialer := server.NewDialer(cimdFetchTimeout)
	dialer.Resolver = cimdResolver
	if !cimdAllowPrivateTargets {
		dialer.ControlContext = func(ctx context.Context, network string, address string, c syscall.RawConn) error {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			addr, err := netip.ParseAddr(host)
			if err != nil {
				return err
			}
			if !cimdTarget(addr, port) {
				return fmt.Errorf("refusing a connection to the private address %s", addr)
			}
			return nil
		}
	}

	return &http.Client{
		Timeout: cimdFetchTimeout,
		Transport: &http.Transport{
			TLSClientConfig: cimdTlsClientConfig,
			DialContext: func(ctx context.Context, network string, addr string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				if !cimdAllowPrivateTargets {
					ips, err := cimdResolver.LookupNetIP(ctx, "ip", host)
					if err != nil {
						return nil, err
					}
					for _, ip := range ips {
						if !cimdTarget(ip, port) {
							return nil, fmt.Errorf("refusing a private address for %s", host)
						}
					}
				}
				return dialer.DialContext(ctx, network, addr)
			},
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if cimdMaxRedirects <= len(via) {
				return fmt.Errorf("too many redirects")
			}
			return validateCimdUrl(req.URL)
		},
	}
}

func loadClient(ctx context.Context, clientId string) *Client {
	var client *Client

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				client_type,
				client_name,
				client_uri,
				logo_uri,
				application_type,
				redirect_uris_json,
				scope,
				client_secret_hash
			FROM oauth_client
			WHERE client_id = $1
			`,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var (
					clientType       string
					clientName       *string
					clientUri        *string
					logoUri          *string
					applicationType  string
					redirectUrisJson string
					scope            *string
					secretHash       []byte
				)
				server.Raise(result.Scan(
					&clientType,
					&clientName,
					&clientUri,
					&logoUri,
					&applicationType,
					&redirectUrisJson,
					&scope,
					&secretHash,
				))

				redirectUris := []string{}
				json.Unmarshal([]byte(redirectUrisJson), &redirectUris)

				client = &Client{
					ClientId:        clientId,
					ClientType:      clientType,
					ApplicationType: applicationType,
					RedirectUris:    redirectUris,
					SecretHash:      secretHash,
				}
				if clientName != nil {
					client.ClientName = *clientName
				}
				if clientUri != nil {
					client.ClientUri = *clientUri
				}
				if logoUri != nil {
					client.LogoUri = *logoUri
				}
				if scope != nil {
					client.Scopes = ParseScope(*scope)
				}
			}
		})
	})

	return client
}

func cimdExpired(ctx context.Context, clientId string) bool {
	expired := true

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT metadata_expire_time
			FROM oauth_client
			WHERE client_id = $1
			`,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var expireTime *time.Time
				server.Raise(result.Scan(&expireTime))
				if expireTime != nil {
					expired = server.NowUtc().After(*expireTime)
				}
			}
		})
	})

	return expired
}

func saveClient(ctx context.Context, client *Client, metadataExpireTime time.Time) {
	redirectUrisJson, err := json.Marshal(client.RedirectUris)
	if err != nil {
		panic(err)
	}

	var expireTime *time.Time
	if !metadataExpireTime.IsZero() {
		expireTime = &metadataExpireTime
	}

	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO oauth_client (
				client_id,
				client_type,
				client_name,
				client_uri,
				logo_uri,
				application_type,
				redirect_uris_json,
				scope,
				create_time,
				update_time,
				metadata_expire_time,
				client_secret_hash
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9, $10, $11)
			ON CONFLICT (client_id) DO UPDATE
			SET
				client_type = $2,
				client_name = $3,
				client_uri = $4,
				logo_uri = $5,
				application_type = $6,
				redirect_uris_json = $7,
				scope = $8,
				update_time = $9,
				metadata_expire_time = $10,
				client_secret_hash = $11
			`,
			client.ClientId,
			client.ClientType,
			client.ClientName,
			client.ClientUri,
			client.LogoUri,
			client.ApplicationType,
			string(redirectUrisJson),
			FormatScope(client.Scopes),
			server.NowUtc(),
			expireTime,
			client.SecretHash,
		))
	})
}

// Remembered consent for a (user, client) pair.
type Consent struct {
	UserId    server.Id
	ClientId  string
	NetworkId server.Id
	Scopes    []string
}

// Reports whether the user has already approved every requested scope for this
// client. Any scope outside the remembered set re-prompts.
func ConsentSatisfies(ctx context.Context, userId server.Id, clientId string, requestedScopes []string) bool {
	consent := GetConsent(ctx, userId, clientId)
	if consent == nil {
		return false
	}
	for _, requested := range requestedScopes {
		if !HasScope(consent.Scopes, requested) {
			return false
		}
	}
	return true
}

func GetConsent(ctx context.Context, userId server.Id, clientId string) *Consent {
	var consent *Consent

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT network_id, scope
			FROM oauth_consent
			WHERE user_id = $1 AND client_id = $2
			`,
			userId,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var (
					networkId server.Id
					scope     string
				)
				server.Raise(result.Scan(&networkId, &scope))
				consent = &Consent{
					UserId:    userId,
					ClientId:  clientId,
					NetworkId: networkId,
					Scopes:    ParseScope(scope),
				}
			}
		})
	})

	return consent
}

// Records approval, unioning with anything already approved so a narrower
// later grant does not silently drop permissions the client still relies on.
func SaveConsent(ctx context.Context, consent *Consent) {
	server.Tx(ctx, func(tx server.PgTx) {
		saveConsentInTx(ctx, tx, consent)
	})
}

func saveConsentInTx(ctx context.Context, tx server.PgTx, consent *Consent) {
	scopes := append([]string{}, consent.Scopes...)
	result, err := tx.Query(
		ctx,
		`
		SELECT scope
		FROM oauth_consent
		WHERE user_id = $1 AND client_id = $2
		`,
		consent.UserId,
		consent.ClientId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var scope string
			server.Raise(result.Scan(&scope))
			for _, existing := range ParseScope(scope) {
				if !HasScope(scopes, existing) {
					scopes = append(scopes, existing)
				}
			}
		}
	})

	server.RaisePgResult(tx.Exec(
		ctx,
		`
		INSERT INTO oauth_consent (
			user_id,
			client_id,
			network_id,
			scope,
			create_time,
			update_time
		)
		VALUES ($1, $2, $3, $4, $5, $5)
		ON CONFLICT (user_id, client_id) DO UPDATE
		SET
			network_id = $3,
			scope = $4,
			update_time = $5
		`,
		consent.UserId,
		consent.ClientId,
		consent.NetworkId,
		FormatScope(scopes),
		server.NowUtc(),
	))
}

// Disconnects a client: the remembered consent is dropped and every refresh
// token the client holds is revoked. Access tokens already issued stay valid
// until they expire, which is why they are short.
func RevokeConsent(ctx context.Context, userId server.Id, clientId string) {
	familyIds := []server.Id{}

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT DISTINCT family_id
			FROM oauth_refresh_token
			WHERE user_id = $1 AND client_id = $2 AND revoke_time IS NULL
			`,
			userId,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var familyId server.Id
				server.Raise(result.Scan(&familyId))
				familyIds = append(familyIds, familyId)
			}
		})
	})

	for _, familyId := range familyIds {
		RevokeRefreshTokenFamily(ctx, familyId)
	}

	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			DELETE FROM oauth_consent
			WHERE user_id = $1 AND client_id = $2
			`,
			userId,
			clientId,
		))
	})
}

// Strips any scope the server does not support, so an unknown scope is
// ignored rather than granted.
func FilterSupportedScopes(requestedScopes []string) []string {
	supported := SupportedScopes()
	scopes := []string{}
	for _, requested := range requestedScopes {
		if HasScope(supported, requested) && !HasScope(scopes, requested) {
			scopes = append(scopes, requested)
		}
	}
	return scopes
}

// The canonical resource identifier, per rfc 8707 / rfc 9728: no fragment, and
// no trailing slash so it matches the audience minted into tokens.
func CanonicalResource(resource string) (string, error) {
	resourceUrl, err := url.Parse(resource)
	if err != nil {
		return "", err
	}
	if resourceUrl.Scheme == "" || resourceUrl.Host == "" {
		return "", fmt.Errorf("resource must be an absolute uri")
	}
	if resourceUrl.Fragment != "" {
		return "", fmt.Errorf("resource must not have a fragment")
	}
	resourceUrl.Path = strings.TrimSuffix(resourceUrl.Path, "/")
	canonical := resourceUrl.String()
	// the width of the code's and the refresh token's resource column
	if !storableText(canonical, maxResourceLength) {
		return "", fmt.Errorf("resource is too long")
	}
	return canonical, nil
}

// oauth_authorization_code.resource and oauth_refresh_token.resource
const maxResourceLength = 1024
