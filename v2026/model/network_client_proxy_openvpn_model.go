package model

// The OpenVPN profiles of hosted proxies (proxy repo openvpn.go, the bridge;
// proxy_client_openvpn_profile_schema.go, the table).
//
// A profile is a client certificate and a tls-crypt-v2 key, both made here and
// returned in the .ovpn file. The profile table keeps the certificate's
// SHA-256 and public metadata. A keyed replacement also keeps the sealed
// download for its retry window. After that, a lost file requires a new
// profile. Each proxy device takes one WireGuard or OpenVPN tunnel.
//
// A proxy has a current profile and, for PreviousProfileTimeout after a new
// one, the profile before it. Revoking deletes rows; the proxy's hosts read the
// change and end the revoked profiles' sessions. The revoke records what it
// revoked (proxy_client_openvpn_profile_revoke), so a repeat answers as it did.
// A replaced profile's row goes at the first run after it expires of the
// taskworker's hourly sweep (RemoveExpiredProxyOpenVpnProfiles).
//
// OpenVPN is the plan feature openvpn_proxy (pro.yml), read live. The bridge
// runs inside the operator, so its tunnel has no sealed session, as for the
// WireGuard bridge.

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"gopkg.in/yaml.v3"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/proxy/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/yamlerror"
)

// The proxy.yml service name of a block's OpenVPN port, which serves udp and
// tcp on the same number.
const ProxyOpenVpnService = "ovpn"

// The tuning of hosted proxies' OpenVPN profiles.
type ProxyOpenVpnSettings struct {
	// How long the profile a new one replaces goes on working, as for a
	// WireGuard config. Non-positive ends it at once.
	PreviousProfileTimeout time.Duration
	// New profiles of one proxy: at most one per interval and so many a UTC
	// day.
	NewProfileMinInterval time.Duration
	NewProfilesPerDay     int
	// How long a proxy host block's word that it serves OpenVPN stands, and
	// how often it gives it again.
	HostCapabilityTtl      time.Duration
	HostCapabilityInterval time.Duration
}

// A new instance on every call.
func DefaultProxyOpenVpnSettings() *ProxyOpenVpnSettings {
	return &ProxyOpenVpnSettings{
		PreviousProfileTimeout: 30 * 24 * time.Hour,
		NewProfileMinInterval:  1 * time.Minute,
		NewProfilesPerDay:      20,
		HostCapabilityTtl:      3 * time.Minute,
		HostCapabilityInterval: 1 * time.Minute,
	}
}

// A profile as the api shows it. The list (/network/proxies) shows the public
// fields; the answer that makes a profile shows every field, the only time
// the file and its keys are shown.
type OpenVpnProfile struct {
	ProfileId  server.Id `json:"profile_id"`
	ServerName string    `json:"server_name"`
	// 0 in the list when proxy.yml no longer has the proxy's host
	Port       int        `json:"port"`
	Transport  string     `json:"transport"`
	CreateTime time.Time  `json:"create_time"`
	ExpireTime *time.Time `json:"expire_time,omitempty"`

	Ovpn           string `json:"ovpn,omitempty"`
	CaCert         string `json:"ca_cert,omitempty"`
	ClientCert     string `json:"client_cert,omitempty"`
	ClientKey      string `json:"client_key,omitempty"`
	TlsCryptV2Key  string `json:"tls_crypt_v2_key,omitempty"`
	VerifyX509Name string `json:"verify_x509_name,omitempty"`
	DataCipher     string `json:"data_cipher,omitempty"`
	TlsVersionMin  string `json:"tls_version_min,omitempty"`
}

// Printed, a profile names itself and no key. See fmt.Stringer.
func (self OpenVpnProfile) String() string {
	return fmt.Sprintf("openvpn profile %s", self.ProfileId)
}

// See fmt.GoStringer.
func (self OpenVpnProfile) GoString() string {
	return self.String()
}

// What a proxy host keeps of a profile: what it checks a client against.
type ProxyOpenVpnProfileKey struct {
	ProfileId         server.Id
	CertificateSha256 [32]byte
	Transport         string
	CreateTime        time.Time
	// nil for the current profile; a replaced one works until then
	ExpireTime *time.Time
}

func (self *ProxyOpenVpnProfileKey) live(now time.Time) bool {
	return self.ExpireTime == nil || now.Before(*self.ExpireTime)
}

// HostOpenVpnProfiles lists the profiles a proxy host accepts for the proxy at
// now. Nil for a proxy without OpenVPN, and for a proxy client from a read that
// does not load them.
func (self *ProxyClient) HostOpenVpnProfiles(now time.Time) []*ProxyOpenVpnProfileKey {
	if !self.openvpnProfilesLoaded {
		return nil
	}
	var profiles []*ProxyOpenVpnProfileKey
	for _, profile := range self.openvpnProfiles {
		if profile.live(now) {
			profiles = append(profiles, profile)
		}
	}
	return profiles
}

// OpenVpnProfilesLoaded is whether the read of the proxy client loaded its
// OpenVPN profiles, so that HostOpenVpnProfiles is its whole set: an empty set
// from such a read means the proxy has none.
func (self *ProxyClient) OpenVpnProfilesLoaded() bool {
	return self.openvpnProfilesLoaded
}

// Testing_NewProxyClientWithOpenVpnProfiles gives a proxy client the profiles a
// read at readTime would have loaded, for tests without a database.
func Testing_NewProxyClientWithOpenVpnProfiles(proxyClient ProxyClient, readTime time.Time, profiles ...*ProxyOpenVpnProfileKey) *ProxyClient {
	proxyClient.openvpnProfiles = profiles
	proxyClient.openvpnProfilesLoaded = true
	proxyClient.wgPeersReadTime = readTime
	return &proxyClient
}

// The vault's openvpn.yml: what a proxy host serves with, and what the api
// issues with but the CA key, which is openvpn_issuer.yml's alone, so a proxy
// host need not hold it.
type OpenVpnVaultConfig struct {
	CaCert     string `yaml:"ca_cert"`
	ServerCert string `yaml:"server_cert"`
	ServerKey  string `yaml:"server_key"`
	// The first wraps the keys of new profiles; every one unwraps, so a
	// rotated key goes on working beside its successor.
	TlsCryptV2ServerKeys []string `yaml:"tls_crypt_v2_server_keys"`
	// The key exchange is not a setting: the bridge offers X25519MLKEM768
	// first and accepts X25519 from a client without it, the owner's choice
	// (2026-12-10), and urnetwork_proxy_openvpn_key_exchanges counts each
	// (proxy DefaultOpenVpnProxySettings).
	// Empty: any of TLS 1.3's suites. TLS_AES_256_GCM_SHA384: that suite
	// alone, written into each profile and enforced, which a client that
	// cannot set its suites (some router UIs) cannot meet.
	Tls13CipherSuite string `yaml:"tls13_cipher_suite"`
}

type openVpnIssuerVaultConfig struct {
	CaKey string `yaml:"ca_key"`
}

// What a new trust's files say: the CA for 20 years, the server certificate
// for 5, renewed by issuing another with the same CA.
const (
	OpenVpnCaValidity                = 20 * 365 * 24 * time.Hour
	OpenVpnServerCertificateValidity = 5 * 365 * 24 * time.Hour
)

// Reads openvpn.yml. A missing file is an error; nothing about OpenVPN works
// without it.
func LoadOpenVpnVaultConfig() (*OpenVpnVaultConfig, error) {
	configBytes, err := openVpnVaultBytes("openvpn.yml")
	if err != nil {
		return nil, err
	}
	var config OpenVpnVaultConfig
	decoder := yaml.NewDecoder(bytes.NewReader(configBytes))
	// a setting the bridge does not have is refused, not ignored, so a file
	// cannot seem to choose what is locked (the key exchange, for one)
	decoder.KnownFields(true)
	if err := decoder.Decode(&config); err != nil {
		return nil, yamlerror.Decode("openvpn.yml", configBytes, &config, err)
	}
	if config.CaCert == "" || len(config.TlsCryptV2ServerKeys) == 0 {
		return nil, errors.New("openvpn.yml has no ca_cert or no tls_crypt_v2_server_keys")
	}
	switch config.Tls13CipherSuite {
	case "", "TLS_AES_256_GCM_SHA384":
	default:
		return nil, errors.New("openvpn.yml tls13_cipher_suite must be empty or TLS_AES_256_GCM_SHA384")
	}
	return &config, nil
}

func openVpnVaultBytes(name string) ([]byte, error) {
	resource, err := server.Vault.SimpleResource(name)
	if err != nil {
		return nil, fmt.Errorf("%s is not readable: %w", name, err)
	}
	return resource.BytesE()
}

// The pinned TLS 1.3 suite, or 0.
func (self *OpenVpnVaultConfig) PinnedTls13CipherSuite() uint16 {
	if self.Tls13CipherSuite == "TLS_AES_256_GCM_SHA384" {
		return tls.TLS_AES_256_GCM_SHA384
	}
	return 0
}

// The issuer of profiles, from openvpn.yml and openvpn_issuer.yml. Read on
// every call: profiles are made rarely, and a vault change needs no restart.
func loadOpenVpnIssuer() (*proxy.OpenVpnIssuer, error) {
	config, err := LoadOpenVpnVaultConfig()
	if err != nil {
		return nil, err
	}
	issuerBytes, err := openVpnVaultBytes("openvpn_issuer.yml")
	if err != nil {
		return nil, err
	}
	var issuerConfig openVpnIssuerVaultConfig
	if err := yaml.Unmarshal(issuerBytes, &issuerConfig); err != nil || issuerConfig.CaKey == "" {
		return nil, errors.New("openvpn_issuer.yml has no ca_key")
	}
	profileTls := proxy.OpenVpnProfileTls{Tls13CipherSuite: config.Tls13CipherSuite}
	return proxy.NewOpenVpnIssuer(
		[]byte(config.CaCert),
		[]byte(issuerConfig.CaKey),
		[]byte(config.TlsCryptV2ServerKeys[0]),
		profileTls,
	)
}

// The requests that make an OpenVPN profile, by what they are (create: with a
// new proxy; new: for a proxy that exists) and how they ended.
var proxyOpenVpnProfileRequestsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "openvpn_profile_requests_total",
		Help:      "Requests for a hosted proxy OpenVPN profile, by op (create: with a new proxy; new: for a proxy that exists; revoke) and result (ok, unavailable: no proxy host block serves OpenVPN; rate_limited; not_allowed: the plan does not include OpenVPN; not_found; invalid)",
	},
	[]string{"op", "result"},
)

func init() {
	prometheus.MustRegister(proxyOpenVpnProfileRequestsCounter)
}

const (
	proxyOpenVpnOpCreate = "create"
	proxyOpenVpnOpNew    = "new"
	proxyOpenVpnOpRevoke = "revoke"

	proxyOpenVpnResultOk          = "ok"
	proxyOpenVpnResultUnavailable = "unavailable"
	proxyOpenVpnResultRateLimited = "rate_limited"
	proxyOpenVpnResultNotAllowed  = "not_allowed"
	proxyOpenVpnResultNotFound    = "not_found"
	proxyOpenVpnResultInvalid     = "invalid"
)

func countProxyOpenVpnProfileRequest(op string, result string) {
	proxyOpenVpnProfileRequestsCounter.WithLabelValues(op, result).Inc()
}

// The word of a proxy host block that it serves OpenVPN: the fingerprints of
// the CA and the tls-crypt-v2 server key it serves with, so the api places a
// profile only where it works.
func proxyOpenVpnCapabilityKey(proxyHost string, block string) string {
	return fmt.Sprintf("{povpn_%s_%s}", proxyHost, block)
}

// AnnounceProxyOpenVpnCapability gives the block's word for ttl.
func AnnounceProxyOpenVpnCapability(ctx context.Context, proxyHost string, block string, fingerprints []string, ttl time.Duration) {
	server.Redis(ctx, func(r server.RedisClient) {
		server.Raise(r.Set(
			ctx,
			proxyOpenVpnCapabilityKey(proxyHost, block),
			strings.Join(fingerprints, ","),
			ttl,
		).Err())
	})
}

// The blocks, of those the config lists with an OpenVPN port, whose word holds
// every one of the fingerprints. A Redis failure leaves none.
func proxyOpenVpnCapableHosts(
	ctx context.Context,
	hosts map[string]map[string]map[string]int,
	fingerprints []string,
) map[string]map[string]map[string]int {
	capableHosts := map[string]map[string]map[string]int{}
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			for host, blockServicePorts := range hosts {
				for block, servicePorts := range blockServicePorts {
					if servicePorts[ProxyOpenVpnService] <= 0 {
						continue
					}
					value, err := r.Get(ctx, proxyOpenVpnCapabilityKey(host, block)).Result()
					if errors.Is(err, redis.Nil) {
						continue
					}
					server.Raise(err)
					held := strings.Split(value, ",")
					capable := true
					for _, fingerprint := range fingerprints {
						if !slices.Contains(held, fingerprint) {
							capable = false
						}
					}
					if !capable {
						continue
					}
					if capableHosts[host] == nil {
						capableHosts[host] = map[string]map[string]int{}
					}
					capableHosts[host][block] = servicePorts
				}
			}
		})
	}, func(error) {
		capableHosts = nil
	})
	return capableHosts
}

// Testing_AnnounceProxyOpenVpnCapability gives every block of the configured
// proxy hosts the word that it serves OpenVPN with the vault's trust, as a
// live proxy host gives it.
func Testing_AnnounceProxyOpenVpnCapability(ctx context.Context, ttl time.Duration) {
	issuer, err := loadOpenVpnIssuer()
	server.Raise(err)
	for proxyHost, blockServicePorts := range LoadServerProxyConfig().Hosts {
		for block := range blockServicePorts {
			AnnounceProxyOpenVpnCapability(ctx, proxyHost, block, issuer.Fingerprints(), ttl)
		}
	}
}

// The refusals of an OpenVPN create, before anything is created. nil when the
// create may go on, with the issuer and the hosts it may place the proxy on.
func proxyOpenVpnCreatePlan(
	ctx context.Context,
	networkId server.Id,
	proxyConfig *ProxyConfig,
) (issuer *proxy.OpenVpnIssuer, hosts map[string]map[string]map[string]int, transport string, refusal *AuthNetworkClientError) {
	if proxyConfig.EnableWg {
		countProxyOpenVpnProfileRequest(proxyOpenVpnOpCreate, proxyOpenVpnResultInvalid)
		return nil, nil, "", &AuthNetworkClientError{
			Message: "A proxy carries WireGuard or OpenVPN, not both. Create one proxy for each.",
		}
	}
	transport = proxyConfig.OpenVpnTransport
	if transport == "" {
		transport = proxy.OpenVpnTransportUdp
	}
	if !proxy.ValidOpenVpnTransport(transport) {
		countProxyOpenVpnProfileRequest(proxyOpenVpnOpCreate, proxyOpenVpnResultInvalid)
		return nil, nil, "", &AuthNetworkClientError{
			Message: `openvpn_transport must be "udp" or "tcp".`,
		}
	}
	if !NetworkFeatureAllowed(ctx, networkId, FeatureOpenVpnProxy) {
		countProxyOpenVpnProfileRequest(proxyOpenVpnOpCreate, proxyOpenVpnResultNotAllowed)
		return nil, nil, "", &AuthNetworkClientError{
			UpgradeRequired: true,
			Message:         "OpenVPN is a UR Pro feature. Upgrade to UR Pro to create OpenVPN proxies.",
			agentMessage:    "The network's plan doesn't include OpenVPN proxies. A person can add a plan at " + agentPlanUrl + ".",
		}
	}
	unavailable := &AuthNetworkClientError{
		OpenVpnUnavailable: true,
		Message:            "No proxy host can serve OpenVPN right now. Try again in a few minutes.",
	}
	issuer, err := loadOpenVpnIssuer()
	if err != nil {
		glog.Errorf("[ovpn]no issuer: %s\n", err)
		countProxyOpenVpnProfileRequest(proxyOpenVpnOpCreate, proxyOpenVpnResultUnavailable)
		return nil, nil, "", unavailable
	}
	hosts = proxyOpenVpnCapableHosts(ctx, LoadServerProxyConfig().Hosts, issuer.Fingerprints())
	if len(hosts) == 0 {
		countProxyOpenVpnProfileRequest(proxyOpenVpnOpCreate, proxyOpenVpnResultUnavailable)
		return nil, nil, "", unavailable
	}
	return issuer, hosts, transport, nil
}

// Issues a profile for the proxy and stores what its hosts check. The answer
// is the profile with every field, shown this once.
func insertProxyOpenVpnProfileInTx(
	ctx context.Context,
	tx server.PgTx,
	issuer *proxy.OpenVpnIssuer,
	proxyId server.Id,
	proxyHost string,
	block string,
	port int,
	transport string,
	createTime time.Time,
) (*OpenVpnProfile, error) {
	if port <= 0 {
		return nil, fmt.Errorf("proxy host block has no %s port", ProxyOpenVpnService)
	}
	profileId := server.NewId()
	issued, err := issuer.IssueProfile(proxy.OpenVpnProfileId(profileId.Bytes()), proxyHost, port, transport, createTime)
	if err != nil {
		return nil, err
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
		INSERT INTO proxy_client_openvpn_profile (
			profile_id,
			proxy_id,
			proxy_host,
			block,
			transport,
			certificate_sha256,
			create_time,
			expire_time
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULL)
		`,
		profileId,
		proxyId,
		proxyHost,
		block,
		transport,
		issued.CertificateSha256[:],
		createTime,
	))
	return &OpenVpnProfile{
		ProfileId:      profileId,
		ServerName:     proxyHost,
		Port:           port,
		Transport:      transport,
		CreateTime:     createTime,
		Ovpn:           issued.Ovpn,
		CaCert:         issued.CaCertPem,
		ClientCert:     issued.ClientCertPem,
		ClientKey:      issued.ClientKeyPem,
		TlsCryptV2Key:  issued.TlsCryptV2KeyPem,
		VerifyX509Name: proxy.OpenVpnServerName,
		DataCipher:     proxy.OpenVpnDataCipher,
		TlsVersionMin:  "1.3",
	}, nil
}

type ProxyOpenVpnProfileArgs struct {
	// the proxy, by its client id
	ClientId server.Id `json:"client_id"`
	// udp or tcp; empty keeps the transport of the profile used until now
	Transport string `json:"transport,omitempty"`
	// ends the profile used until now at once
	RevokePrevious bool `json:"revoke_previous,omitempty"`
}

type ProxyOpenVpnProfileResult struct {
	// the download for this operation, including its keyed retries
	OpenVpnProfile *OpenVpnProfile `json:"openvpn_profile,omitempty"`
	// when the profile used until now stops; absent when it already did
	PreviousExpireTime *time.Time                `json:"previous_expire_time,omitempty"`
	Error              *ProxyOpenVpnProfileError `json:"error,omitempty"`
}

type ProxyOpenVpnProfileError struct {
	Message         string `json:"message"`
	RateLimited     bool   `json:"rate_limited,omitempty"`
	UpgradeRequired bool   `json:"upgrade_required,omitempty"`
	Unavailable     bool   `json:"unavailable,omitempty"`
}

func proxyOpenVpnProfileRefusal(result string, refusal *ProxyOpenVpnProfileError) *ProxyOpenVpnProfileResult {
	countProxyOpenVpnProfileRequest(proxyOpenVpnOpNew, result)
	return &ProxyOpenVpnProfileResult{Error: refusal}
}

const proxyNotFoundMessage = "Not a proxy of this network."

// The proxy of a client id of the network, its host and block, and whether it
// has WireGuard. found is false for an id that is not an active proxy of the
// network.
func findNetworkProxyInConn(
	ctx context.Context,
	conn server.PgCanQuery,
	networkId server.Id,
	clientId server.Id,
	forUpdate bool,
) (proxyId server.Id, proxyHost string, block string, hasWg bool, found bool) {
	query := `
		SELECT
			proxy_client.proxy_id,
			proxy_client.proxy_host,
			proxy_client.block,
			proxy_client.client_ipv4 IS NOT NULL
		FROM proxy_client
		INNER JOIN network_client ON
			network_client.client_id = proxy_client.client_id AND
			network_client.network_id = $2 AND
			network_client.active
		WHERE proxy_client.client_id = $1
		`
	if forUpdate {
		query += ` FOR UPDATE OF proxy_client`
	}
	result, err := conn.Query(ctx, query, clientId, networkId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&proxyId, &proxyHost, &block, &hasWg))
			found = true
		}
	})
	return
}

// CreateProxyOpenVpnProfile gives a hosted proxy of the caller's network a new
// profile. The profile used until now goes on working for
// PreviousProfileTimeout, unless revoked; the one before that ends. Any proxy
// without WireGuard may get one, an HTTP-only proxy included.
func CreateProxyOpenVpnProfile(
	args *ProxyOpenVpnProfileArgs,
	clientSession *session.ClientSession,
	settings *ProxyOpenVpnSettings,
) (*ProxyOpenVpnProfileResult, error) {
	return CreateProxyOpenVpnProfileWithRecord(args, clientSession, settings, nil)
}

// Records the fully issued profile in the same transaction as its rotation.
// The caller can raise in record to roll the rotation back if it lost the key.
func CreateProxyOpenVpnProfileWithRecord(
	args *ProxyOpenVpnProfileArgs,
	clientSession *session.ClientSession,
	settings *ProxyOpenVpnSettings,
	record func(server.PgTx, *ProxyOpenVpnProfileResult),
) (*ProxyOpenVpnProfileResult, error) {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	now := proxyOpenVpnNow()

	if clientSession.ByJwt.ClientId != nil {
		// the router refuses a client token before this
		return proxyOpenVpnProfileRefusal(proxyOpenVpnResultNotFound, &ProxyOpenVpnProfileError{Message: proxyNotFoundMessage}), nil
	}
	if args.Transport != "" && !proxy.ValidOpenVpnTransport(args.Transport) {
		return proxyOpenVpnProfileRefusal(proxyOpenVpnResultInvalid, &ProxyOpenVpnProfileError{Message: `transport must be "udp" or "tcp".`}), nil
	}

	var proxyId server.Id
	var proxyHost, block string
	var hasWg, found bool
	server.Db(ctx, func(conn server.PgConn) {
		proxyId, proxyHost, block, hasWg, found = findNetworkProxyInConn(ctx, conn, networkId, args.ClientId, false)
	})
	if !found {
		return proxyOpenVpnProfileRefusal(proxyOpenVpnResultNotFound, &ProxyOpenVpnProfileError{Message: proxyNotFoundMessage}), nil
	}
	if hasWg {
		return proxyOpenVpnProfileRefusal(proxyOpenVpnResultInvalid, &ProxyOpenVpnProfileError{
			Message: "This proxy has WireGuard. A proxy carries WireGuard or OpenVPN, not both.",
		}), nil
	}
	if !NetworkFeatureAllowed(ctx, networkId, FeatureOpenVpnProxy) {
		return proxyOpenVpnProfileRefusal(proxyOpenVpnResultNotAllowed, &ProxyOpenVpnProfileError{
			UpgradeRequired: true,
			Message: planRefusalMessage(
				clientSession,
				"OpenVPN is a UR Pro feature. Upgrade to UR Pro to use OpenVPN.",
				"The network's plan doesn't include OpenVPN. A person can add a plan at "+agentPlanUrl+".",
			),
		}), nil
	}
	unavailable := &ProxyOpenVpnProfileError{
		Unavailable: true,
		Message:     "This proxy's host cannot serve OpenVPN right now. The profile you have keeps working. Try again later, or make a new proxy.",
	}
	issuer, err := loadOpenVpnIssuer()
	if err != nil {
		glog.Errorf("[ovpn]no issuer: %s\n", err)
		return proxyOpenVpnProfileRefusal(proxyOpenVpnResultUnavailable, unavailable), nil
	}
	_, servicePorts, hostKnown := serverProxyConfigOfHost(proxyHost, block)
	if !hostKnown {
		return proxyOpenVpnProfileRefusal(proxyOpenVpnResultUnavailable, unavailable), nil
	}
	capableHosts := proxyOpenVpnCapableHosts(ctx, map[string]map[string]map[string]int{
		proxyHost: {block: servicePorts},
	}, issuer.Fingerprints())
	if _, capable := capableHosts[proxyHost][block]; !capable {
		return proxyOpenVpnProfileRefusal(proxyOpenVpnResultUnavailable, unavailable), nil
	}

	reservation, allowed := reserveRotateCounts(
		ctx,
		"povpn-new",
		"povpn-newd",
		args.ClientId,
		now,
		settings.NewProfileMinInterval,
		settings.NewProfilesPerDay,
	)
	if !allowed {
		return proxyOpenVpnProfileRefusal(proxyOpenVpnResultRateLimited, &ProxyOpenVpnProfileError{
			RateLimited: true,
			Message:     fmt.Sprintf("A proxy gets at most one new OpenVPN profile a minute and %d a day.", settings.NewProfilesPerDay),
		}), nil
	}
	made := false
	defer func() {
		if !made {
			// only profiles that were made count
			reservation.release(ctx)
		}
	}()

	var result *ProxyOpenVpnProfileResult
	server.Tx(ctx, func(tx server.PgTx) {
		result = nil
		_, _, _, hasWg, found := findNetworkProxyInConn(ctx, tx, networkId, args.ClientId, true)
		if !found || hasWg {
			return
		}
		var previousExpireTime *time.Time
		current := currentProxyOpenVpnProfileInTx(ctx, tx, proxyId)
		transport := args.Transport
		if transport == "" {
			transport = proxy.OpenVpnTransportUdp
			if current != nil {
				transport = current.Transport
			}
		}
		// the profile replaced before ends now
		server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM proxy_client_openvpn_profile WHERE proxy_id = $1 AND expire_time IS NOT NULL`,
			proxyId,
		))
		if current != nil {
			if args.RevokePrevious || settings.PreviousProfileTimeout <= 0 {
				server.RaisePgResult(tx.Exec(
					ctx,
					`DELETE FROM proxy_client_openvpn_profile WHERE proxy_id = $1`,
					proxyId,
				))
			} else {
				expireTime := now.Add(settings.PreviousProfileTimeout)
				previousExpireTime = &expireTime
				server.RaisePgResult(tx.Exec(
					ctx,
					`UPDATE proxy_client_openvpn_profile SET expire_time = $2 WHERE proxy_id = $1 AND expire_time IS NULL`,
					proxyId,
					expireTime,
				))
			}
		}
		profile, err := insertProxyOpenVpnProfileInTx(
			ctx,
			tx,
			issuer,
			proxyId,
			proxyHost,
			block,
			servicePorts[ProxyOpenVpnService],
			transport,
			now,
		)
		server.Raise(err)
		insertProxyClientChangeInTx(ctx, tx, proxyHost, block, proxyId)
		result = &ProxyOpenVpnProfileResult{
			OpenVpnProfile:     profile,
			PreviousExpireTime: previousExpireTime,
		}
		if record != nil {
			record(tx, result)
		}
	})
	if result == nil {
		return proxyOpenVpnProfileRefusal(proxyOpenVpnResultNotFound, &ProxyOpenVpnProfileError{Message: proxyNotFoundMessage}), nil
	}
	made = true
	// the change row is the durable wakeup; the hosts also poll it
	server.HandleError(func() {
		publishProxyClient(ctx, &ProxyClient{ProxyId: proxyId, ProxyHost: proxyHost, Block: block})
	})
	countProxyOpenVpnProfileRequest(proxyOpenVpnOpNew, proxyOpenVpnResultOk)
	return result, nil
}

// The proxy's current profile, or nil.
func currentProxyOpenVpnProfileInTx(ctx context.Context, tx server.PgTx, proxyId server.Id) *ProxyOpenVpnProfileKey {
	for _, profile := range loadProxyOpenVpnProfilesInConn(ctx, tx, []server.Id{proxyId})[proxyId] {
		if profile.ExpireTime == nil {
			return profile
		}
	}
	return nil
}

type ProxyOpenVpnRevokeArgs struct {
	ClientId server.Id `json:"client_id"`
	// the one profile to revoke; nil revokes all of the proxy's
	ProfileId *server.Id `json:"profile_id,omitempty"`
}

type ProxyOpenVpnRevokeResult struct {
	// in id order, which is the order they were made in
	RevokedProfileIds []server.Id              `json:"revoked_profile_ids"`
	Error             *ProxyOpenVpnRevokeError `json:"error,omitempty"`
}

type ProxyOpenVpnRevokeError struct {
	Message string `json:"message"`
}

// RevokeProxyOpenVpnProfiles revokes one or every profile of a hosted proxy of
// the caller's network. The proxy's hosts end the revoked profiles' sessions
// when they read the change, within seconds.
//
// Idempotent, and a repeat answers as the revoke did (owner 2026-12-15): the
// revoke records each profile it deletes (proxy_client_openvpn_profile_revoke)
// in its transaction, with the change row it writes, so a request whose answer
// was lost and is sent again finds them revoked, names them again and writes
// nothing. With a profile id, a profile of the proxy that a revoke revoked is
// named again, and an id that was never the proxy's, another proxy's profile
// among them, is refused. Without one, a proxy left with no profile names the
// profiles of the revoke that left it so: only a revoke leaves a proxy that had
// profiles with none, since a new profile always leaves a current one and the
// sweep never takes a current one. A proxy that never had a profile names none.
// Profiles ended other ways (replaced, revoke_previous, expired) are not
// recorded, and naming one is refused, as before.
func RevokeProxyOpenVpnProfiles(
	args *ProxyOpenVpnRevokeArgs,
	clientSession *session.ClientSession,
) (*ProxyOpenVpnRevokeResult, error) {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	now := proxyOpenVpnNow()
	notFound := func(message string) (*ProxyOpenVpnRevokeResult, error) {
		countProxyOpenVpnProfileRequest(proxyOpenVpnOpRevoke, proxyOpenVpnResultNotFound)
		return &ProxyOpenVpnRevokeResult{RevokedProfileIds: []server.Id{}, Error: &ProxyOpenVpnRevokeError{Message: message}}, nil
	}
	if clientSession.ByJwt.ClientId != nil {
		return notFound(proxyNotFoundMessage)
	}

	var proxyId server.Id
	var proxyHost, block string
	found := false
	// whether this revoke deleted rows, rather than found them revoked
	changed := false
	revoked := []server.Id{}
	server.Tx(ctx, func(tx server.PgTx) {
		// reset in case the tx is retried
		changed = false
		revoked = []server.Id{}
		proxyId, proxyHost, block, _, found = findNetworkProxyInConn(ctx, tx, networkId, args.ClientId, true)
		if !found {
			return
		}
		scanProfileIds := func(query string, queryArgs ...any) {
			result, err := tx.Query(ctx, query, queryArgs...)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var profileId server.Id
					server.Raise(result.Scan(&profileId))
					revoked = append(revoked, profileId)
				}
			})
		}
		if args.ProfileId != nil {
			scanProfileIds(
				`DELETE FROM proxy_client_openvpn_profile WHERE proxy_id = $1 AND profile_id = $2 RETURNING profile_id`,
				proxyId,
				*args.ProfileId,
			)
		} else {
			scanProfileIds(
				`DELETE FROM proxy_client_openvpn_profile WHERE proxy_id = $1 RETURNING profile_id`,
				proxyId,
			)
		}
		if 0 < len(revoked) {
			changed = true
			changeId := insertProxyClientChangeInTx(ctx, tx, proxyHost, block, proxyId)
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				INSERT INTO proxy_client_openvpn_profile_revoke (
					profile_id,
					proxy_id,
					change_id,
					revoke_time
				)
				SELECT revoked.profile_id, $2::uuid, $3::bigint, $4::timestamp
				FROM unnest($1::uuid[]) AS revoked(profile_id)
				`,
				idStrings(revoked),
				proxyId,
				changeId,
				now,
			))
			return
		}
		// nothing left to revoke: what a revoke of the proxy revoked before,
		// the named profile, or the profiles of the proxy's last revoke
		if args.ProfileId != nil {
			scanProfileIds(
				`
				SELECT profile_id
				FROM proxy_client_openvpn_profile_revoke
				WHERE proxy_id = $1 AND profile_id = $2
				`,
				proxyId,
				*args.ProfileId,
			)
		} else {
			scanProfileIds(
				`
				SELECT profile_id
				FROM proxy_client_openvpn_profile_revoke
				WHERE
					proxy_id = $1 AND
					change_id = (
						SELECT max(change_id)
						FROM proxy_client_openvpn_profile_revoke
						WHERE proxy_id = $1
					)
				`,
				proxyId,
			)
		}
	})
	if !found {
		return notFound(proxyNotFoundMessage)
	}
	if args.ProfileId != nil && len(revoked) == 0 {
		return notFound("Not an OpenVPN profile of this proxy.")
	}
	if changed {
		server.HandleError(func() {
			publishProxyClient(ctx, &ProxyClient{ProxyId: proxyId, ProxyHost: proxyHost, Block: block})
		})
	}
	slices.SortFunc(revoked, func(a server.Id, b server.Id) int {
		return a.Cmp(b)
	})
	countProxyOpenVpnProfileRequest(proxyOpenVpnOpRevoke, proxyOpenVpnResultOk)
	return &ProxyOpenVpnRevokeResult{RevokedProfileIds: revoked}, nil
}

// RemoveExpiredProxyOpenVpnProfiles deletes up to limit replaced profiles whose
// expire_time is at or before now. No proxy host serves a profile once it has
// expired (ProxyOpenVpnProfileKey.live) and nothing else reads it, so its row
// goes now rather than at the proxy's next new profile, a revoke or the proxy's
// removal. Each proxy that lost a profile gets a change row, so its hosts also
// drop the profile from memory at their next poll. A current profile, which has
// no expire_time, never goes here. Returns how many rows went; a full batch may
// leave more.
func RemoveExpiredProxyOpenVpnProfiles(ctx context.Context, now time.Time, limit int) (removedCount int64) {
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		// reset in case the tx is retried
		removedCount = 0
		proxyBlocks := map[server.Id][2]string{}
		result, err := tx.Query(
			ctx,
			`
			DELETE FROM proxy_client_openvpn_profile
			USING (
				SELECT profile_id
				FROM proxy_client_openvpn_profile
				WHERE expire_time <= $1
				ORDER BY expire_time
				LIMIT $2
			) expired
			WHERE
				proxy_client_openvpn_profile.profile_id = expired.profile_id AND
				proxy_client_openvpn_profile.expire_time <= $1
			RETURNING
				proxy_client_openvpn_profile.proxy_id,
				proxy_client_openvpn_profile.proxy_host,
				proxy_client_openvpn_profile.block
			`,
			now.UTC(),
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var proxyId server.Id
				var proxyHost, block string
				server.Raise(result.Scan(&proxyId, &proxyHost, &block))
				proxyBlocks[proxyId] = [2]string{proxyHost, block}
				removedCount += 1
			}
		})
		for proxyId, proxyBlock := range proxyBlocks {
			insertProxyClientChangeInTx(ctx, tx, proxyBlock[0], proxyBlock[1], proxyId)
		}
	})
	countRetentionDeletedRows(RetentionTableProxyClientOpenVpnProfile, removedCount)
	return
}

// The profiles of the proxies, each proxy's current one first.
func loadProxyOpenVpnProfilesInConn(
	ctx context.Context,
	conn server.PgCanQuery,
	proxyIds []server.Id,
) map[server.Id][]*ProxyOpenVpnProfileKey {
	proxyIdProfiles := map[server.Id][]*ProxyOpenVpnProfileKey{}
	if len(proxyIds) == 0 {
		return proxyIdProfiles
	}
	result, err := conn.Query(
		ctx,
		`
		SELECT
			proxy_id,
			profile_id,
			transport,
			certificate_sha256,
			create_time,
			expire_time
		FROM proxy_client_openvpn_profile
		WHERE proxy_id = ANY($1::uuid[])
		ORDER BY proxy_id, expire_time DESC NULLS FIRST, create_time DESC
		`,
		idStrings(proxyIds),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			proxyId, profile := scanProxyOpenVpnProfile(result)
			proxyIdProfiles[proxyId] = append(proxyIdProfiles[proxyId], profile)
		}
	})
	return proxyIdProfiles
}

// As loadProxyOpenVpnProfilesInConn, every profile of a (host, block), for a
// full read of it.
func loadBlockProxyOpenVpnProfilesInConn(
	ctx context.Context,
	conn server.PgCanQuery,
	proxyHost string,
	block string,
) map[server.Id][]*ProxyOpenVpnProfileKey {
	proxyIdProfiles := map[server.Id][]*ProxyOpenVpnProfileKey{}
	result, err := conn.Query(
		ctx,
		`
		SELECT
			proxy_id,
			profile_id,
			transport,
			certificate_sha256,
			create_time,
			expire_time
		FROM proxy_client_openvpn_profile
		WHERE proxy_host = $1 AND block = $2
		ORDER BY proxy_id, expire_time DESC NULLS FIRST, create_time DESC
		`,
		proxyHost,
		block,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			proxyId, profile := scanProxyOpenVpnProfile(result)
			proxyIdProfiles[proxyId] = append(proxyIdProfiles[proxyId], profile)
		}
	})
	return proxyIdProfiles
}

func scanProxyOpenVpnProfile(result server.PgResult) (proxyId server.Id, profile *ProxyOpenVpnProfileKey) {
	profile = &ProxyOpenVpnProfileKey{}
	var certificateSha256 []byte
	server.Raise(result.Scan(
		&proxyId,
		&profile.ProfileId,
		&profile.Transport,
		&certificateSha256,
		&profile.CreateTime,
		&profile.ExpireTime,
	))
	copy(profile.CertificateSha256[:], certificateSha256)
	return
}

// Gives each proxy client its profiles, as setProxyClientWgPeers gives its
// peers, in the same read.
func setProxyClientOpenVpnProfiles(
	proxyClients map[server.Id]*ProxyClient,
	proxyIdProfiles map[server.Id][]*ProxyOpenVpnProfileKey,
) {
	for proxyId, proxyClient := range proxyClients {
		proxyClient.openvpnProfiles = proxyIdProfiles[proxyId]
		proxyClient.openvpnProfilesLoaded = true
	}
}

// addProxyOpenVpnProfilesToClientList shows each proxy's live profiles, the
// current one first, with their public fields only.
func addProxyOpenVpnProfilesToClientList(ctx context.Context, result *NetworkClientsResult) {
	proxyClients := map[server.Id]*ProxyClient{}
	for _, client := range result.Clients {
		if client.ProxyClient != nil {
			proxyClients[client.ProxyClient.ProxyId] = client.ProxyClient
		}
	}
	if len(proxyClients) == 0 {
		return
	}
	var proxyIdProfiles map[server.Id][]*ProxyOpenVpnProfileKey
	server.Db(ctx, func(conn server.PgConn) {
		proxyIdProfiles = loadProxyOpenVpnProfilesInConn(ctx, conn, slices.Collect(maps.Keys(proxyClients)))
	})
	now := proxyOpenVpnNow()
	for proxyId, profiles := range proxyIdProfiles {
		proxyClient := proxyClients[proxyId]
		// no ports for a host that proxy.yml no longer has
		_, servicePorts, _ := serverProxyConfigOfHost(proxyClient.ProxyHost, proxyClient.Block)
		port := servicePorts[ProxyOpenVpnService]
		for _, profile := range profiles {
			if !profile.live(now) {
				continue
			}
			proxyClient.OpenVpnProfiles = append(proxyClient.OpenVpnProfiles, &OpenVpnProfile{
				ProfileId:  profile.ProfileId,
				ServerName: proxyClient.ProxyHost,
				Port:       port,
				Transport:  profile.Transport,
				CreateTime: profile.CreateTime,
				ExpireTime: profile.ExpireTime,
			})
		}
	}
}

var proxyOpenVpnNow = server.NowUtc

// Testing_SetProxyOpenVpnNow replaces the clock of profiles.
func Testing_SetProxyOpenVpnNow(now func() time.Time) func() {
	previous := proxyOpenVpnNow
	proxyOpenVpnNow = now
	return func() {
		proxyOpenVpnNow = previous
	}
}

// OpenVpnVaultFiles makes the vault's openvpn.yml and openvpn_issuer.yml from
// a new trust, with the default key exchange and no pinned suite, for
// `bringyourctl proxy openvpn-keygen`.
func OpenVpnVaultFiles(
	caCertPem []byte,
	caKeyPem []byte,
	serverCertPem []byte,
	serverKeyPem []byte,
	tlsCryptV2ServerKeyPem []byte,
) (openVpnYml []byte, issuerYml []byte, err error) {
	openVpnYml, err = yaml.Marshal(&OpenVpnVaultConfig{
		CaCert:               string(caCertPem),
		ServerCert:           string(serverCertPem),
		ServerKey:            string(serverKeyPem),
		TlsCryptV2ServerKeys: []string{string(tlsCryptV2ServerKeyPem)},
	})
	if err != nil {
		return nil, nil, err
	}
	issuerYml, err = yaml.Marshal(&openVpnIssuerVaultConfig{CaKey: string(caKeyPem)})
	return openVpnYml, issuerYml, err
}
