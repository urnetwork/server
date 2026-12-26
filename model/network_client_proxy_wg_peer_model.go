package model

// The WireGuard peers of a hosted proxy.
//
// A proxy made without a secret has one peer: the key and tunnel address in its
// proxy_client json, which also keeps the private key and the config, and shows
// them in every proxies list. Those are the proxies made before shared secrets,
// and those whose create did not ask for one while a secret was given only when
// asked (before 2026-12-09, or with wg_preshared_key asked or off). They keep
// working as they are.
//
// A proxy that was given a config with a secret has its peers in
// proxy_client_wg_peer instead (proxy_client_wg_peer_schema.go): the current
// one, and for a time the one before it. The json's wg_config then names no
// peer any more. Of such a config only the public key, the tunnel address and
// the sealed secret are kept, so it is shown once, in the answer that makes it:
// the create of a proxy, which has a secret unless wg_preshared_key says
// otherwise (GetProxyWgSecretMode), or CreateProxyWgConfig, which gives a proxy
// a new key pair and a secret.
//
// WireGuard gives each tunnel address to one peer, so a new config takes a new
// address, and the config before it keeps its own while it works:
// ProxyWgSettings.PreviousPeerTimeout, or until the next new config, or not at
// all when the caller revokes it. proxy_client's own address and public key are
// always the current peer's, so one unique index keeps the addresses in use
// apart, and the addresses of replaced peers are excluded from a new draw. A
// replaced peer's row, with its sealed secret and its address, goes at the
// first run after it expires of the taskworker's hourly sweep
// (RemoveExpiredProxyWgPeers).
//
// What a proxy host of an older release sees: the json, unchanged until a
// proxy's second new config or until the sweep removes the replaced config's
// peer, so a replaced config without a secret still works there until then; and
// no peer of this table, so none is ever added without its secret.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	mathrand "math/rand/v2"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/proxy"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The tuning of hosted proxies' WireGuard configs.
type ProxyWgSettings struct {
	// How long the config a new one replaces goes on working. 30 days: long
	// enough to move every device that holds it, short enough that a config
	// without a secret does not stay for good (owner, 2026-12-04).
	// Non-positive ends it at once.
	PreviousPeerTimeout time.Duration
	// The new configs of one proxy are at most one per interval and so many a
	// UTC day: each one moves a peer on the proxy's host. Non-positive limits
	// allow none.
	NewConfigMinInterval time.Duration
	NewConfigsPerDay     int
	// How long a proxy host block's word that it can set secrets stands, and
	// how often it gives it again. Three minutes over one: two lost renewals
	// do not take a live block out, and a block that went back to a release
	// without secrets stops being offered within three minutes.
	HostCapabilityTtl      time.Duration
	HostCapabilityInterval time.Duration
}

// A new instance on every call.
func DefaultProxyWgSettings() *ProxyWgSettings {
	return &ProxyWgSettings{
		PreviousPeerTimeout:    30 * 24 * time.Hour,
		NewConfigMinInterval:   1 * time.Minute,
		NewConfigsPerDay:       20,
		HostCapabilityTtl:      3 * time.Minute,
		HostCapabilityInterval: 1 * time.Minute,
	}
}

// When new WireGuard configs get a secret: wg_preshared_key in the config's
// proxy.yml, one of three words. It is read on every call, so a change needs no
// restart.
//   - always, the default: every new config (owner, 2026-12-09: "Every new
//     config"). A create that finds no proxy block able to set the secret is
//     refused, never answered without it.
//   - asked: a create that asks for one, and every new config of a proxy that
//     exists. What a create got before 2026-12-09.
//   - off: none. A request that asks for one is refused, never answered
//     without it; a create that does not ask works as it did before secrets.
//     This is the way back.
//
// A config made without a secret is never changed by the mode: it works until
// its proxy is removed or given a new config.
type ProxyWgSecretMode string

const (
	ProxyWgSecretModeOff    ProxyWgSecretMode = "off"
	ProxyWgSecretModeAsked  ProxyWgSecretMode = "asked"
	ProxyWgSecretModeAlways ProxyWgSecretMode = "always"

	// what a proxy.yml without the key, or no proxy.yml, gives
	proxyWgSecretModeDefault = ProxyWgSecretModeAlways

	proxyWgSecretModeKey = "wg_preshared_key"
)

// GetProxyWgSecretMode reads the switch. A missing resource or key is always. A
// value that is none of the three is off, with an error line: the switch is the
// way back, and a mistyped way back must not leave it on.
func GetProxyWgSecretMode() ProxyWgSecretMode {
	resource, err := server.Config.SimpleResource("proxy.yml")
	if err != nil {
		// an absent resource is the default; an unreadable one is reported
		if !errors.Is(err, server.ErrResourceNotFound) || errors.Is(err, server.ErrResourceUnavailable) {
			glog.Errorf("[wg]proxy.yml is unreadable; %s is off\n", proxyWgSecretModeKey)
			return ProxyWgSecretModeOff
		}
		return proxyWgSecretModeDefault
	}
	values, err := resource.ParseE()
	if err != nil {
		glog.Errorf("[wg]proxy.yml does not parse; %s is off\n", proxyWgSecretModeKey)
		return ProxyWgSecretModeOff
	}
	value, ok := values[proxyWgSecretModeKey]
	if !ok {
		return proxyWgSecretModeDefault
	}
	if text, ok := value.(string); ok {
		switch mode := ProxyWgSecretMode(text); mode {
		case ProxyWgSecretModeOff, ProxyWgSecretModeAsked, ProxyWgSecretModeAlways:
			return mode
		}
	}
	glog.Errorf("[wg]proxy.yml: %s must be off, asked or always, not %v (%T); it is off\n", proxyWgSecretModeKey, value, value)
	return ProxyWgSecretModeOff
}

// The requests that make a WireGuard config, by what they are (create: with a
// new proxy; new: for a proxy that exists), whether the config has a secret, and
// how they ended. It shows who still gets configs without one.
var proxyWgConfigRequestsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "wg_config_requests_total",
		Help:      "Requests for a hosted proxy WireGuard config, by op (create: with a new proxy; new: for a proxy that exists), secret (yes, no) and result (ok, no_host: no proxy host block that can set secrets; off: secrets are turned off; rate_limited; not_allowed: the plan does not include WireGuard; not_found)",
	},
	[]string{"op", "secret", "result"},
)

func init() {
	prometheus.MustRegister(proxyWgConfigRequestsCounter)
}

const (
	proxyWgConfigOpCreate = "create"
	proxyWgConfigOpNew    = "new"

	proxyWgConfigResultOk          = "ok"
	proxyWgConfigResultNoHost      = "no_host"
	proxyWgConfigResultOff         = "off"
	proxyWgConfigResultRateLimited = "rate_limited"
	proxyWgConfigResultNotAllowed  = "not_allowed"
	proxyWgConfigResultNotFound    = "not_found"
)

func countProxyWgConfigRequest(op string, secret bool, result string) {
	secretLabel := "no"
	if secret {
		secretLabel = "yes"
	}
	proxyWgConfigRequestsCounter.WithLabelValues(op, secretLabel, result).Inc()
}

// ProxyWgPeer is one WireGuard peer of a proxy, as its host adds it.
type ProxyWgPeer struct {
	ClientPublicKey string
	ClientIpv4      netip.Addr
	// the host key the peer's config names
	ProxyPublicKey string
	CreateTime     time.Time
	// nil for the current peer; a replaced peer works until then
	ExpireTime *time.Time
	// whether the peer has a secret
	Preshared bool
	// the secret. Empty for a peer without one, and for one whose stored
	// secret did not open, which its host must leave out.
	PresharedKey WgSecret
}

// Printed, a peer names its public key and no secret. See fmt.Stringer.
func (self ProxyWgPeer) String() string {
	return fmt.Sprintf("wg peer %s at %s", self.ClientPublicKey, self.ClientIpv4)
}

// See fmt.GoStringer.
func (self ProxyWgPeer) GoString() string {
	return self.String()
}

// Whether the peer works at now.
func (self *ProxyWgPeer) live(now time.Time) bool {
	return self.ExpireTime == nil || now.Before(*self.ExpireTime)
}

// Whether the peer has a secret that could not be read, so its host cannot add
// it.
func (self *ProxyWgPeer) SecretUnreadable() bool {
	return self.Preshared && self.PresharedKey == ""
}

// HostWgPeers lists the peers a proxy host adds for the proxy at now: the live
// ones of its table rows, or, for a proxy that has no row, the one its json
// names. Nil for a proxy without WireGuard. The proxy client must come from a
// read that loads the rows (GetProxyClientsSince, GetActiveProxyTunnelClients,
// GetProxyClient); for any other it is nil, and the host adds nothing.
func (self *ProxyClient) HostWgPeers(now time.Time) []*ProxyWgPeer {
	if self.wgPeersReadTime.IsZero() {
		return nil
	}
	if 0 < len(self.wgPeers) {
		peers := []*ProxyWgPeer{}
		for _, peer := range self.wgPeers {
			if peer.live(now) {
				peers = append(peers, peer)
			}
		}
		return peers
	}
	if self.WgConfig == nil {
		return nil
	}
	return []*ProxyWgPeer{
		{
			ClientPublicKey: self.WgConfig.ClientPublicKey,
			ClientIpv4:      self.WgConfig.ClientIpv4,
			ProxyPublicKey:  self.WgConfig.ProxyPublicKey,
			CreateTime:      self.CreateTime,
		},
	}
}

// Gives a proxy client just created the peers a read of it would load.
func (self *ProxyClient) setCreatedWgPeers() {
	self.wgPeersReadTime = self.CreateTime
	if self.WgConfig != nil && self.WgConfig.HasPresharedKey {
		self.wgPeers = []*ProxyWgPeer{
			{
				ClientPublicKey: self.WgConfig.ClientPublicKey,
				ClientIpv4:      self.WgConfig.ClientIpv4,
				ProxyPublicKey:  self.WgConfig.ProxyPublicKey,
				CreateTime:      self.CreateTime,
				Preshared:       true,
				PresharedKey:    self.WgConfig.PresharedKey,
			},
		}
	}
}

// WgPeersReadTime is when the read that loaded the proxy's peers began, which
// orders two reads of one proxy. Zero when none loaded them.
func (self *ProxyClient) WgPeersReadTime() time.Time {
	return self.wgPeersReadTime
}

// Testing_NewProxyClientWithWgPeers gives a proxy client the peers a read at
// readTime would have loaded, for tests without a database. With no peer it is
// a proxy that has no row, whose peer its WgConfig names.
func Testing_NewProxyClientWithWgPeers(proxyClient ProxyClient, readTime time.Time, peers ...*ProxyWgPeer) *ProxyClient {
	proxyClient.wgPeers = peers
	proxyClient.wgPeersReadTime = readTime
	return &proxyClient
}

// The rows of the proxies, each proxy's current peer first. The stored secrets
// are opened only when open is set, for a host; a list needs none.
func loadProxyWgPeersInConn(
	ctx context.Context,
	conn server.PgCanQuery,
	open bool,
	proxyIds []server.Id,
) map[server.Id][]*ProxyWgPeer {
	proxyIdPeers := map[server.Id][]*ProxyWgPeer{}
	if len(proxyIds) == 0 {
		return proxyIdPeers
	}
	result, err := conn.Query(
		ctx,
		`
		SELECT
			proxy_id,
			client_public_key,
			client_ipv4,
			proxy_public_key,
			preshared_key_sealed,
			create_time,
			expire_time
		FROM proxy_client_wg_peer
		WHERE proxy_id = ANY($1::uuid[])
		ORDER BY proxy_id, expire_time DESC NULLS FIRST, client_public_key
		`,
		idStrings(proxyIds),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			proxyId, peer := scanProxyWgPeer(result, open)
			proxyIdPeers[proxyId] = append(proxyIdPeers[proxyId], peer)
		}
	})
	return proxyIdPeers
}

// As loadProxyWgPeersInConn, every row of a (host, block), for a full read of
// it.
func loadBlockProxyWgPeersInConn(
	ctx context.Context,
	conn server.PgCanQuery,
	proxyHost string,
	block string,
) map[server.Id][]*ProxyWgPeer {
	proxyIdPeers := map[server.Id][]*ProxyWgPeer{}
	result, err := conn.Query(
		ctx,
		`
		SELECT
			proxy_id,
			client_public_key,
			client_ipv4,
			proxy_public_key,
			preshared_key_sealed,
			create_time,
			expire_time
		FROM proxy_client_wg_peer
		WHERE proxy_host = $1 AND block = $2
		ORDER BY proxy_id, expire_time DESC NULLS FIRST, client_public_key
		`,
		proxyHost,
		block,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			proxyId, peer := scanProxyWgPeer(result, true)
			proxyIdPeers[proxyId] = append(proxyIdPeers[proxyId], peer)
		}
	})
	return proxyIdPeers
}

func scanProxyWgPeer(result server.PgResult, open bool) (proxyId server.Id, peer *ProxyWgPeer) {
	peer = &ProxyWgPeer{}
	var clientIpv4 int64
	var sealed *string
	server.Raise(result.Scan(
		&proxyId,
		&peer.ClientPublicKey,
		&clientIpv4,
		&peer.ProxyPublicKey,
		&sealed,
		&peer.CreateTime,
		&peer.ExpireTime,
	))
	peer.ClientIpv4 = IntToIpv4(clientIpv4)
	peer.Preshared = sealed != nil
	if sealed != nil && open {
		secret, err := openProxyWgSecret(proxyId, peer.ClientPublicKey, *sealed)
		if err != nil {
			// the host leaves the peer out and counts it
			glog.Errorf("[wg][%s]a peer's shared secret could not be opened: %s\n", proxyId, err)
		}
		peer.PresharedKey = secret
	}
	return
}

// Gives each proxy client its rows, so a host can tell a proxy without rows
// from one not read.
func setProxyClientWgPeers(
	proxyClients map[server.Id]*ProxyClient,
	proxyIdPeers map[server.Id][]*ProxyWgPeer,
	readTime time.Time,
) {
	for proxyId, proxyClient := range proxyClients {
		proxyClient.wgPeers = proxyIdPeers[proxyId]
		proxyClient.wgPeersReadTime = readTime
	}
}

// The word of a proxy host block that it sets secrets: the fingerprints of the
// sealing keys it opens them with, so the api can tell that it holds the one the
// api seals with. Short lived, so a block that stops giving it, such as one that
// went back to an older release, is soon not offered secrets.
func proxyWgSecretCapabilityKey(proxyHost string, block string) string {
	return fmt.Sprintf("{pwpsk_%s_%s}", proxyHost, block)
}

// AnnounceProxyWgSecretCapability gives the block's word for ttl. Nothing is
// said by a process that holds no sealing key.
func AnnounceProxyWgSecretCapability(ctx context.Context, proxyHost string, block string, ttl time.Duration) {
	fingerprints, err := proxyWgSecretKeyFingerprints()
	server.Raise(err)
	server.Redis(ctx, func(r server.RedisClient) {
		server.Raise(r.Set(
			ctx,
			proxyWgSecretCapabilityKey(proxyHost, block),
			strings.Join(fingerprints, ","),
			ttl,
		).Err())
	})
}

// The blocks of hosts that can set secrets this process seals, of those the
// config lists. A Redis failure, or no key to seal with, leaves none: what
// cannot be asked cannot be relied on.
func proxyWgSecretCapableHosts(
	ctx context.Context,
	hosts map[string]map[string]map[string]int,
) map[string]map[string]map[string]int {
	fingerprints, err := proxyWgSecretKeyFingerprints()
	if err != nil {
		glog.Errorf("[wg]%s\n", err)
		return nil
	}
	capableHosts := map[string]map[string]map[string]int{}
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			// each key has a hash tag of its own (different slots), so each is
			// read on its own rather than with one mget
			for host, blockServicePorts := range hosts {
				for block, servicePorts := range blockServicePorts {
					value, err := r.Get(ctx, proxyWgSecretCapabilityKey(host, block)).Result()
					if errors.Is(err, redis.Nil) {
						continue
					}
					server.Raise(err)
					if !slices.Contains(strings.Split(value, ","), fingerprints[0]) {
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

// Testing_ProxyWgSecretCapable reports whether the api would give the block's
// new configs a secret.
func Testing_ProxyWgSecretCapable(ctx context.Context, proxyHost string, block string) bool {
	capableHosts := proxyWgSecretCapableHosts(ctx, map[string]map[string]map[string]int{
		proxyHost: {block: {}},
	})
	_, capable := capableHosts[proxyHost][block]
	return capable
}

// Testing_AnnounceProxyWgSecretCapability gives every block of the configured
// proxy hosts the word that it sets secrets, for ttl, as a live proxy host gives
// it, so a test can make WireGuard configs: every new one has a secret.
func Testing_AnnounceProxyWgSecretCapability(ctx context.Context, ttl time.Duration) {
	for proxyHost, blockServicePorts := range LoadServerProxyConfig().Hosts {
		for block := range blockServicePorts {
			AnnounceProxyWgSecretCapability(ctx, proxyHost, block, ttl)
		}
	}
}

// allocateProxyClientIpv4InTx draws a tunnel address no peer of the (host,
// block) has: neither a proxy's current one, nor one a replaced config still
// uses. The insert into proxy_client that follows keeps it, under the unique
// index. A block with no free address panics with server.PgRetry, so the
// transaction retries.
func allocateProxyClientIpv4InTx(
	ctx context.Context,
	tx server.PgTx,
	serverProxyConfig ServerProxyConfig,
	proxyAliasHosts ProxyAliasHosts,
	proxyHost string,
	block string,
) (clientIpv4 int64) {
	query := `
		SELECT
			proxy_client_ipv4.client_ipv4
		FROM proxy_client_ipv4
		LEFT JOIN proxy_client ON
			proxy_client.proxy_host = $1 AND
			proxy_client.block = $2 AND
			proxy_client.client_ipv4 = proxy_client_ipv4.client_ipv4
		WHERE
			$3 <= proxy_client_ipv4.sequence_id AND
			proxy_client.client_ipv4 IS NULL AND
			NOT EXISTS (
				SELECT 1
				FROM proxy_client_wg_peer
				WHERE
					proxy_client_wg_peer.proxy_host = $1 AND
					proxy_client_wg_peer.block = $2 AND
					proxy_client_wg_peer.client_ipv4 = proxy_client_ipv4.client_ipv4
			)
		ORDER BY proxy_client_ipv4.sequence_id
		LIMIT 1
		`
	args := []any{
		proxyHost,
		block,
		mathrand.IntN((31 * ProxyClientIpv4Count) / 32),
	}
	// A host that also serves alias hosts (ProxyAliasHosts) holds its own
	// and its aliases' clients in one WireGuard peer table keyed by tunnel
	// address, so a new client of any of them takes only an address none of the
	// others uses in the block. The peers are asked for by one list of hosts:
	// with the host itself behind an OR, the index is searched without the host.
	// A host that shares with none runs the plain query.
	if sharedHosts := proxyTunnelAddressHosts(serverProxyConfig, proxyAliasHosts, proxyHost, block); 0 < len(sharedHosts) {
		query = `
		SELECT
			proxy_client_ipv4.client_ipv4
		FROM proxy_client_ipv4
		LEFT JOIN proxy_client ON
			proxy_client.proxy_host = $1 AND
			proxy_client.block = $2 AND
			proxy_client.client_ipv4 = proxy_client_ipv4.client_ipv4
		WHERE
			$3 <= proxy_client_ipv4.sequence_id AND
			proxy_client.client_ipv4 IS NULL AND
			NOT EXISTS (
				SELECT 1
				FROM proxy_client alias_proxy_client
				WHERE
					alias_proxy_client.proxy_host = ANY($4) AND
					alias_proxy_client.block = $2 AND
					alias_proxy_client.client_ipv4 = proxy_client_ipv4.client_ipv4
			) AND
			NOT EXISTS (
				SELECT 1
				FROM proxy_client_wg_peer
				WHERE
					proxy_client_wg_peer.proxy_host = ANY(array_append($4, $1)) AND
					proxy_client_wg_peer.block = $2 AND
					proxy_client_wg_peer.client_ipv4 = proxy_client_ipv4.client_ipv4
			)
		ORDER BY proxy_client_ipv4.sequence_id
		LIMIT 1
		`
		args = append(args, sharedHosts)
	}

	result, err := tx.Query(ctx, query, args...)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&clientIpv4))
		} else {
			panic(&server.PgRetry{})
		}
	})
	return
}

// The other hosts whose tunnel addresses a new config of the (host, block)
// leaves alone: those that share a peer table with the host now
// (ProxyAliasHosts), and, for a host that is not listed, every listed host with
// the block, since any of them may serve its clients later.
func proxyTunnelAddressHosts(
	serverProxyConfig ServerProxyConfig,
	proxyAliasHosts ProxyAliasHosts,
	proxyHost string,
	block string,
) []string {
	hosts := proxyAliasHosts.SharedHosts(proxyHost)
	if _, listed := serverProxyConfig.Hosts[proxyHost][block]; !listed {
		for host, blockServicePorts := range serverProxyConfig.Hosts {
			if _, ok := blockServicePorts[block]; ok && host != proxyHost {
				hosts = append(hosts, host)
			}
		}
	}
	slices.Sort(hosts)
	return slices.Compact(hosts)
}

// newProxyWgConfig makes a client's key pair, and a secret when asked, and the
// config that holds them.
func newProxyWgConfig(
	proxyHost string,
	wgPort int,
	proxyPublicKey string,
	clientIpv4 int64,
	presharedKey bool,
) (*WgConfig, error) {
	clientPrivateKey, clientPublicKey, err := proxy.WgGenKeyPairStrings()
	if err != nil {
		return nil, err
	}
	var secret WgSecret
	if presharedKey {
		secretStr, err := proxy.WgGenPresharedKeyString()
		if err != nil {
			return nil, err
		}
		secret = WgSecret(secretStr)
	}
	clientAddr := IntToIpv4(clientIpv4)
	return &WgConfig{
		WgProxyPort:      wgPort,
		ClientPrivateKey: clientPrivateKey,
		ClientPublicKey:  clientPublicKey,
		ProxyPublicKey:   proxyPublicKey,
		ClientIpv4:       clientAddr,
		PresharedKey:     secret,
		HasPresharedKey:  presharedKey,
		Config: proxyWgConfigText(
			clientPrivateKey,
			clientAddr,
			proxyPublicKey,
			secret,
			fmt.Sprintf("%s:%d", proxyHost, wgPort),
		),
	}, nil
}

// The comment lines every WireGuard config starts with, as the proxy repo's
// openVpnProfileText starts each OpenVPN profile. The proxy's end of the tunnel
// runs inside the operator, so the tunnel has no sealed session, and the file
// says so wherever it is kept or shared (owner, 2026-12-14).
const proxyWgConfigHeader = "# URnetwork WireGuard config\n" +
	"# The tunnel ends on URnetwork's servers and has no sealed session.\n" +
	"# Where a device can run the URnetwork app, the app is the most private path.\n"

// The config file of a WireGuard client, with a PresharedKey line exactly when
// there is a secret.
//
// It starts with proxyWgConfigHeader and a blank line. wg-quick, wg(8) and the
// WireGuard apps read from a '#' to the end of its line as a comment, so a
// client reads the same config as without them.
//
// PersistentKeepalive keeps the client sending even when idle, so it detects a
// dead session (e.g. proxy instance restart) and re-handshakes on its own within
// the rekey/reject window (~2-3min). It also keeps the client's NAT mapping
// open. Without it an idle client never notices a server restart and the tunnel
// appears permanently dead until new client traffic.
//
// The config names no MTU, as WireGuard's own configs do, so the client keeps
// its default (1420 for wg-quick and the desktop apps) (owner, 2026-12-07:
// "Keep the 1420 default + clamp"). The tunnel carries 1280 byte inner
// packets; the proxy clamps the tcp mss of the peer's connections to them in
// both directions (server/proxy wg_mss_clamp.go).
func proxyWgConfigText(
	clientPrivateKey string,
	clientAddr netip.Addr,
	proxyPublicKey string,
	secret WgSecret,
	endpoint string,
) string {
	presharedKeyLine := ""
	if secret != "" {
		presharedKeyLine = fmt.Sprintf("PresharedKey = %s\n", secret.Reveal())
	}
	return proxyWgConfigHeader + "\n" + fmt.Sprintf(
		`[Interface]
PrivateKey = %s
Address = %s/32
DNS = 1.1.1.1

[Peer]
PublicKey = %s
%sEndpoint = %s
AllowedIPs = 0.0.0.0/0
PersistentKeepalive = 25`,
		clientPrivateKey,
		clientAddr,
		proxyPublicKey,
		presharedKeyLine,
		endpoint,
	)
}

// insertProxyWgPeerInTx stores the current peer of a proxy from its new config:
// the public key, the address and the secret as sealProxyWgSecret sealed it.
func insertProxyWgPeerInTx(
	ctx context.Context,
	tx server.PgTx,
	proxyId server.Id,
	proxyHost string,
	block string,
	wgConfig *WgConfig,
	sealedPresharedKey string,
	createTime time.Time,
) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
		INSERT INTO proxy_client_wg_peer (
			proxy_id,
			client_public_key,
			proxy_host,
			block,
			client_ipv4,
			proxy_public_key,
			preshared_key_sealed,
			create_time,
			expire_time
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULL)
		`,
		proxyId,
		wgConfig.ClientPublicKey,
		proxyHost,
		block,
		Ipv4ToInt(wgConfig.ClientIpv4),
		wgConfig.ProxyPublicKey,
		sealedPresharedKey,
		createTime,
	))
}

// Writes the change row that the proxy's hosts poll.
func insertProxyClientChangeInTx(
	ctx context.Context,
	tx server.PgTx,
	proxyHost string,
	block string,
	proxyId server.Id,
) (changeId int64) {
	result, err := tx.Query(
		ctx,
		`
		INSERT INTO proxy_client_change (
			proxy_host,
			block,
			proxy_id
		)
		VALUES ($1, $2, $3)
		RETURNING change_id
		`,
		proxyHost,
		block,
		proxyId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&changeId))
		}
	})
	return
}

// What a create with a secret may use: the hosts whose blocks set secrets. The
// error is the caller's refusal.
func proxyWgSecretCreateHosts(
	ctx context.Context,
	mode ProxyWgSecretMode,
	hosts map[string]map[string]map[string]int,
) (capableHosts map[string]map[string]map[string]int, refusal *AuthNetworkClientError) {
	if mode == ProxyWgSecretModeOff {
		countProxyWgConfigRequest(proxyWgConfigOpCreate, true, proxyWgConfigResultOff)
		return nil, &AuthNetworkClientError{
			WgPresharedKeyUnavailable: true,
			Message:                   "WireGuard configs with a shared secret are turned off right now.",
		}
	}
	capableHosts = proxyWgSecretCapableHosts(ctx, hosts)
	if len(capableHosts) == 0 {
		countProxyWgConfigRequest(proxyWgConfigOpCreate, true, proxyWgConfigResultNoHost)
		return nil, &AuthNetworkClientError{
			WgPresharedKeyUnavailable: true,
			Message:                   "No proxy host can make a WireGuard config with a shared secret right now. Try again in a few minutes.",
		}
	}
	return capableHosts, nil
}

type ProxyWgConfigArgs struct {
	// the proxy, by its client id
	ClientId server.Id `json:"client_id"`
	// ends the config used until now at once, for a lost device or a leaked
	// file
	RevokePrevious bool `json:"revoke_previous,omitempty"`
}

type ProxyWgConfigResult struct {
	// shown here and never again
	WgConfig *WgConfig `json:"wg_config,omitempty"`
	// when the config used until now stops; absent when it already did
	PreviousExpireTime *time.Time          `json:"previous_expire_time,omitempty"`
	Error              *ProxyWgConfigError `json:"error,omitempty"`
}

type ProxyWgConfigError struct {
	Message string `json:"message"`
	// one new config a minute and 20 a day per proxy
	RateLimited bool `json:"rate_limited,omitempty"`
	// WireGuard is not in the network's plan
	UpgradeRequired bool `json:"upgrade_required,omitempty"`
	// a secret cannot be set for this proxy right now; the config in use
	// keeps working
	Unavailable bool `json:"unavailable,omitempty"`
}

func proxyWgConfigRefusal(result string, refusal *ProxyWgConfigError) *ProxyWgConfigResult {
	countProxyWgConfigRequest(proxyWgConfigOpNew, true, result)
	return &ProxyWgConfigResult{Error: refusal}
}

// The answer for a client_id that is not a WireGuard proxy of the caller's
// network, a removed proxy included.
func proxyWgConfigNotFound() *ProxyWgConfigResult {
	return proxyWgConfigRefusal(proxyWgConfigResultNotFound, &ProxyWgConfigError{
		Message: "Not a WireGuard proxy of this network.",
	})
}

// CreateProxyWgConfig gives a WireGuard proxy of the caller's network a new
// config: a new key pair, a new tunnel address and a shared secret. The config
// used until now goes on working for PreviousPeerTimeout, unless revoked; the
// one before that ends. The answer holds the config, and nothing can show it
// again. A secret that cannot be set refuses the request and changes nothing.
func CreateProxyWgConfig(
	args *ProxyWgConfigArgs,
	clientSession *session.ClientSession,
	settings *ProxyWgSettings,
) (*ProxyWgConfigResult, error) {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	now := proxyWgConfigNow()

	if clientSession.ByJwt.ClientId != nil {
		// the router refuses a client token before this
		return proxyWgConfigNotFound(), nil
	}

	var proxyId server.Id
	var proxyHost, block string
	found := false
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				proxy_client.proxy_id,
				proxy_client.proxy_host,
				proxy_client.block
			FROM proxy_client
			INNER JOIN network_client ON
				network_client.client_id = proxy_client.client_id AND
				network_client.network_id = $2 AND
				network_client.active
			WHERE
				proxy_client.client_id = $1 AND
				proxy_client.client_ipv4 IS NOT NULL
			`,
			args.ClientId,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&proxyId, &proxyHost, &block))
				found = true
			}
		})
	})
	if !found {
		return proxyWgConfigNotFound(), nil
	}

	if !NetworkFeatureAllowed(ctx, networkId, FeatureWireguardProxy) {
		return proxyWgConfigRefusal(proxyWgConfigResultNotAllowed, &ProxyWgConfigError{
			UpgradeRequired: true,
			Message: planRefusalMessage(
				clientSession,
				"WireGuard is part of UR Pro.",
				"The network's plan doesn't include WireGuard. A person can add a plan at "+agentPlanUrl+".",
			),
		}), nil
	}
	if GetProxyWgSecretMode() == ProxyWgSecretModeOff {
		return proxyWgConfigRefusal(proxyWgConfigResultOff, &ProxyWgConfigError{
			Unavailable: true,
			Message:     "New WireGuard configs are turned off right now. The config you have keeps working.",
		}), nil
	}
	// the proxy stays on its host, also when the host takes no new proxies; the
	// host's word says whether it still runs
	serverProxyConfig := LoadServerProxyConfig()
	servicePorts := serverProxyConfig.BlockServicePorts(proxyHost, block)
	capable := false
	if 0 < servicePorts["wg"] {
		capableHosts := proxyWgSecretCapableHosts(ctx, map[string]map[string]map[string]int{
			proxyHost: {block: servicePorts},
		})
		_, capable = capableHosts[proxyHost][block]
	}
	if !capable {
		return proxyWgConfigRefusal(proxyWgConfigResultNoHost, &ProxyWgConfigError{
			Unavailable: true,
			Message:     "This proxy's host cannot set a shared secret right now. The config you have keeps working. Try again later, or make a new proxy.",
		}), nil
	}

	reservation, allowed := reserveProxyWgConfig(ctx, args.ClientId, now, settings)
	if !allowed {
		return proxyWgConfigRefusal(proxyWgConfigResultRateLimited, &ProxyWgConfigError{
			RateLimited: true,
			Message:     fmt.Sprintf("A proxy gets at most one new WireGuard config a minute and %d a day.", settings.NewConfigsPerDay),
		}), nil
	}
	made := false
	defer func() {
		if !made {
			// only configs that were made count
			reservation.release(ctx)
		}
	}()

	var previousExpireTime *time.Time
	if !args.RevokePrevious && 0 < settings.PreviousPeerTimeout {
		expireTime := now.Add(settings.PreviousPeerTimeout)
		previousExpireTime = &expireTime
	}
	proxyAliasHosts := LoadProxyAliasHosts()
	var wgConfig *WgConfig
	var returnErr error
	server.Tx(ctx, func(tx server.PgTx) {
		// reset in case the tx is retried
		wgConfig, returnErr, found = nil, nil, false
		wgConfig, found, returnErr = replaceProxyWgPeerInTx(
			ctx,
			tx,
			serverProxyConfig,
			proxyAliasHosts,
			proxyId,
			previousExpireTime,
			now,
		)
		server.Raise(returnErr)
	})
	if !found || wgConfig == nil {
		return proxyWgConfigNotFound(), nil
	}
	made = true
	// the change row is the durable wakeup; the hosts also poll it
	server.HandleError(func() {
		publishProxyClient(ctx, &ProxyClient{ProxyId: proxyId, ProxyHost: proxyHost, Block: block})
	})
	countProxyWgConfigRequest(proxyWgConfigOpNew, true, proxyWgConfigResultOk)
	return &ProxyWgConfigResult{
		WgConfig:           wgConfig,
		PreviousExpireTime: previousExpireTime,
	}, nil
}

// replaceProxyWgPeerInTx gives the proxy a new current peer with a secret. The
// peer current until now expires at previousExpireTime, or goes when it is nil;
// any peer replaced before that goes. Not found when the proxy was removed, its
// client deactivated, or its WireGuard taken, since the caller looked.
//
// The proxy_client row is locked first, so new configs of one proxy queue, and
// its address and public key become the new peer's. Its json keeps the first
// config, which a proxy host of an older release still serves, until the second
// new config, when that config has ended.
func replaceProxyWgPeerInTx(
	ctx context.Context,
	tx server.PgTx,
	serverProxyConfig ServerProxyConfig,
	proxyAliasHosts ProxyAliasHosts,
	proxyId server.Id,
	previousExpireTime *time.Time,
	now time.Time,
) (wgConfig *WgConfig, found bool, returnErr error) {
	var proxyHost, block string
	var proxyClientJson string
	result, err := tx.Query(
		ctx,
		`
		SELECT
			proxy_client.proxy_host,
			proxy_client.block,
			proxy_client.proxy_client_json
		FROM proxy_client
		INNER JOIN network_client ON
			network_client.client_id = proxy_client.client_id AND
			network_client.active
		WHERE
			proxy_client.proxy_id = $1 AND
			proxy_client.client_ipv4 IS NOT NULL
		FOR UPDATE OF proxy_client
		`,
		proxyId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&proxyHost, &block, &proxyClientJson))
			found = true
		}
	})
	if !found {
		return
	}
	proxyClient, err := parseProxyClientJson(proxyClientJson)
	if err != nil {
		return nil, true, err
	}
	peers := loadProxyWgPeersInConn(ctx, tx, false, []server.Id{proxyId})[proxyId]

	clientIpv4 := allocateProxyClientIpv4InTx(ctx, tx, serverProxyConfig, proxyAliasHosts, proxyHost, block)
	wgConfig, returnErr = newProxyWgConfig(
		proxyHost,
		serverProxyConfig.BlockServicePorts(proxyHost, block)["wg"],
		serverProxyConfig.Wg.PublicKey,
		clientIpv4,
		true,
	)
	if returnErr != nil {
		return
	}
	sealedPresharedKey, returnErr := sealProxyWgSecret(proxyId, wgConfig.ClientPublicKey, wgConfig.PresharedKey)
	if returnErr != nil {
		return nil, true, returnErr
	}

	// the peer replaced before ends now
	server.RaisePgResult(tx.Exec(
		ctx,
		`DELETE FROM proxy_client_wg_peer WHERE proxy_id = $1 AND expire_time IS NOT NULL`,
		proxyId,
	))
	if 0 < len(peers) {
		if previousExpireTime == nil {
			server.RaisePgResult(tx.Exec(
				ctx,
				`DELETE FROM proxy_client_wg_peer WHERE proxy_id = $1`,
				proxyId,
			))
		} else {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE proxy_client_wg_peer SET expire_time = $2 WHERE proxy_id = $1 AND expire_time IS NULL`,
				proxyId,
				*previousExpireTime,
			))
		}
	} else if proxyClient.WgConfig != nil && previousExpireTime != nil {
		// the config without a secret, from before this table
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO proxy_client_wg_peer (
				proxy_id,
				client_public_key,
				proxy_host,
				block,
				client_ipv4,
				proxy_public_key,
				preshared_key_sealed,
				create_time,
				expire_time
			)
			VALUES ($1, $2, $3, $4, $5, $6, NULL, $7, $8)
			`,
			proxyId,
			proxyClient.WgConfig.ClientPublicKey,
			proxyHost,
			block,
			Ipv4ToInt(proxyClient.WgConfig.ClientIpv4),
			proxyClient.WgConfig.ProxyPublicKey,
			proxyClient.CreateTime,
			*previousExpireTime,
		))
	}

	// the json's config ends with its peer: at the second new config, or now
	// when it is revoked
	if 0 < len(peers) || previousExpireTime == nil {
		proxyClient.WgConfig = nil
	}
	proxyClientJsonBytes, returnErr := proxyClientStoredJson(proxyClient)
	if returnErr != nil {
		return nil, true, returnErr
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
		UPDATE proxy_client
		SET
			client_ipv4 = $2,
			client_public_key = $3,
			proxy_client_json = $4
		WHERE proxy_id = $1
		`,
		proxyId,
		clientIpv4,
		wgConfig.ClientPublicKey,
		proxyClientJsonBytes,
	))
	insertProxyWgPeerInTx(ctx, tx, proxyId, proxyHost, block, wgConfig, sealedPresharedKey, now)
	insertProxyClientChangeInTx(ctx, tx, proxyHost, block, proxyId)
	return
}

// RemoveExpiredProxyWgPeers deletes up to limit replaced peers whose
// expire_time is at or before now, with the sealed secrets and the tunnel
// addresses they kept, so a new config can draw those addresses again. No
// proxy host adds a peer once it has expired (ProxyWgPeer.live), so its row
// goes now rather than at the proxy's next new config or its removal. When the
// peer is the config its proxy's json still holds from before the table, the
// json's config goes with it, as at the proxy's second new config: the json's
// config ends with its peer. Each proxy that lost a peer gets a change row, so
// its hosts detach the peer at their next poll too. A current peer, which has
// no expire_time, never goes here.
//
// The proxies' rows are locked first, in order, as a new config locks its
// proxy's row before its peers, so the two never deadlock. Returns how many
// rows went; a full batch may leave more.
func RemoveExpiredProxyWgPeers(ctx context.Context, now time.Time, limit int) (removedCount int64) {
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		// reset in case the tx is retried
		removedCount = 0
		var expiredProxyIds []string
		var expiredClientPublicKeys []string
		result, err := tx.Query(
			ctx,
			`
			SELECT proxy_id, client_public_key
			FROM proxy_client_wg_peer
			WHERE expire_time <= $1
			ORDER BY expire_time
			LIMIT $2
			`,
			now.UTC(),
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var proxyId server.Id
				var clientPublicKey string
				server.Raise(result.Scan(&proxyId, &clientPublicKey))
				expiredProxyIds = append(expiredProxyIds, proxyId.String())
				expiredClientPublicKeys = append(expiredClientPublicKeys, clientPublicKey)
			}
		})
		if len(expiredClientPublicKeys) == 0 {
			return
		}

		// the proxies' rows first, in order
		proxyClientJsons := map[server.Id]string{}
		result, err = tx.Query(
			ctx,
			`
			SELECT proxy_id, proxy_client_json
			FROM proxy_client
			WHERE proxy_id = ANY($1::uuid[])
			ORDER BY proxy_id
			FOR UPDATE
			`,
			expiredProxyIds,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var proxyId server.Id
				var proxyClientJson string
				server.Raise(result.Scan(&proxyId, &proxyClientJson))
				proxyClientJsons[proxyId] = proxyClientJson
			}
		})

		// then the peers that are still expired
		type proxyBlock struct {
			proxyHost string
			block     string
		}
		proxyBlocks := map[server.Id]proxyBlock{}
		removedClientPublicKeys := map[server.Id][]string{}
		result, err = tx.Query(
			ctx,
			`
			DELETE FROM proxy_client_wg_peer
			USING unnest($1::uuid[], $2::text[]) AS expired (proxy_id, client_public_key)
			WHERE
				proxy_client_wg_peer.proxy_id = expired.proxy_id AND
				proxy_client_wg_peer.client_public_key = expired.client_public_key AND
				proxy_client_wg_peer.expire_time <= $3
			RETURNING
				proxy_client_wg_peer.proxy_id,
				proxy_client_wg_peer.client_public_key,
				proxy_client_wg_peer.proxy_host,
				proxy_client_wg_peer.block
			`,
			expiredProxyIds,
			expiredClientPublicKeys,
			now.UTC(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var proxyId server.Id
				var clientPublicKey string
				var removed proxyBlock
				server.Raise(result.Scan(&proxyId, &clientPublicKey, &removed.proxyHost, &removed.block))
				proxyBlocks[proxyId] = removed
				removedClientPublicKeys[proxyId] = append(removedClientPublicKeys[proxyId], clientPublicKey)
				removedCount += 1
			}
		})

		// the json's config ends with its peer
		for proxyId, clientPublicKeys := range removedClientPublicKeys {
			proxyClientJson, ok := proxyClientJsons[proxyId]
			if !ok {
				continue
			}
			proxyClient, err := parseProxyClientJson(proxyClientJson)
			if err != nil || proxyClient.WgConfig == nil || !slices.Contains(clientPublicKeys, proxyClient.WgConfig.ClientPublicKey) {
				continue
			}
			proxyClient.WgConfig = nil
			proxyClientJsonBytes, err := proxyClientStoredJson(proxyClient)
			server.Raise(err)
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE proxy_client SET proxy_client_json = $2 WHERE proxy_id = $1`,
				proxyId,
				proxyClientJsonBytes,
			))
		}
		for proxyId, removed := range proxyBlocks {
			insertProxyClientChangeInTx(ctx, tx, removed.proxyHost, removed.block, proxyId)
		}
	})
	countRetentionDeletedRows(RetentionTableProxyClientWgPeer, removedCount)
	return
}

var proxyWgConfigNow = server.NowUtc

// Testing_SetProxyWgConfigNow replaces the clock of new configs.
func Testing_SetProxyWgConfigNow(now func() time.Time) func() {
	previous := proxyWgConfigNow
	proxyWgConfigNow = now
	return func() {
		proxyWgConfigNow = previous
	}
}

// A proxy's new configs are limited as its exit rotations are (reserveRotate).
func reserveProxyWgConfig(
	ctx context.Context,
	proxyClientId server.Id,
	now time.Time,
	settings *ProxyWgSettings,
) (reservation *rotateReservation, allowed bool) {
	return reserveRotateCounts(
		ctx,
		"pwg-new",
		"pwg-newd",
		proxyClientId,
		now,
		settings.NewConfigMinInterval,
		settings.NewConfigsPerDay,
	)
}

// addProxyWgPeersToClientList shows the proxies that have their peers in the
// table, with the parts of their current config that may be shown again: never
// a secret, a private key or the config. The json's config of a replaced one is
// left out with them.
func addProxyWgPeersToClientList(ctx context.Context, result *NetworkClientsResult) {
	proxyClients := map[server.Id]*ProxyClient{}
	for _, client := range result.Clients {
		if client.ProxyClient != nil {
			// no list shows a secret, whatever a json holds
			if client.ProxyClient.WgConfig != nil {
				client.ProxyClient.WgConfig.PresharedKey = ""
			}
			proxyClients[client.ProxyClient.ProxyId] = client.ProxyClient
		}
	}
	if len(proxyClients) == 0 {
		return
	}
	proxyIds := slices.Collect(maps.Keys(proxyClients))
	var proxyIdPeers map[server.Id][]*ProxyWgPeer
	server.Db(ctx, func(conn server.PgConn) {
		proxyIdPeers = loadProxyWgPeersInConn(ctx, conn, false, proxyIds)
	})
	if len(proxyIdPeers) == 0 {
		return
	}
	now := proxyWgConfigNow()
	serverProxyConfig := LoadServerProxyConfig()
	for proxyId, peers := range proxyIdPeers {
		proxyClient := proxyClients[proxyId]
		proxyClient.WgConfig = nil
		var previousExpireTime *time.Time
		for _, peer := range peers {
			if peer.ExpireTime == nil {
				proxyClient.WgConfig = &WgConfig{
					WgProxyPort:     serverProxyConfig.BlockServicePorts(proxyClient.ProxyHost, proxyClient.Block)["wg"],
					ClientPublicKey: peer.ClientPublicKey,
					ProxyPublicKey:  peer.ProxyPublicKey,
					ClientIpv4:      peer.ClientIpv4,
					HasPresharedKey: peer.Preshared,
				}
			} else if peer.live(now) {
				previousExpireTime = peer.ExpireTime
			}
		}
		if proxyClient.WgConfig != nil {
			proxyClient.WgConfig.PreviousExpireTime = previousExpireTime
		}
	}
}
