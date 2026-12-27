// Package providertunnel builds an http.Client whose every request egresses
// through one specific urnetwork provider, so what a request made with it sees
// -- the sampled site's answer -- is that provider's egress.
package providertunnel

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/qualityprobe/controlplane"
)

// The operator-provided identity and endpoints the prober uses to
// build tunnels. ClientId is the prober's own client id (so it can exclude
// itself when selecting providers); ByJwt is its network client jwt.
type Config struct {
	// DataOnlyProbe admits the fixed provider after processed registration so
	// the caller's DNS and URL traffic owns evaluation, without provider IpPing.
	// The default retains the ordinary initial/continuous ping behavior.
	DataOnlyProbe bool
	// Keeps each generated client's identity key local when nothing reads it
	// (skipUnreadClientKeyPublication). Only the taskworker's URL probe sets
	// it; every other caller's clients publish as before.
	KeepClientKeysLocal bool

	ApiUrl      string
	PlatformUrl string
	ByJwt       string
	ClientId    connect.Id
	// Country of the provider under test, not the operator or API caller.
	// Only used when no explicit in-tunnel resolver settings were supplied.
	ProviderCountry string
	// The IP families the provider under test advertises (its proven
	// category, connect.IpFamily). A provider that advertises IPv6 gets a
	// dual-stack inner tun, so a URL request forced to IPv6 can reach its site
	// through the provider; its resolver still runs over IPv4 alone when the
	// provider advertises IPv4 (providerResolverForFamily). Every other
	// provider, legacy included, keeps the IPv4-only tun.
	ProviderIpFamily connect.IpFamily
	// Optional immutable override. Host/local resolution is never permitted
	// for provider probes, even when a caller explicitly asks for it.
	DnsResolverSettings *connect.DnsResolverSettings
	// Optional fixed aggregate observer. It records completed DNS waves and
	// their own tunnel's setup state without blocking on a metrics consumer.
	DnsObservations *DnsObservations
	// Optional observation of a longer limit of a URL turn's DNS phase, one a
	// turn, shared by every tunnel the turn opens. It changes no outcome.
	DnsLongLimit *UrlDnsLongLimit
	// Optional probe-owned completed setup diagnostics; never shared across probes.
	SetupObservations *SetupObservations
	// Optional initial-ping aggregate from this tunnel, with no identity labels.
	InitialPingObservations *connect.InitialPingObservations
	// Optional fixed auth-request aggregate. Only this tunnel's synchronous
	// client-mint calls opt in; no application URL or identity is recorded.
	AuthObservations *connect.AuthNetworkClientObservations
	// Platform-owned workers may mint/retire their derived clients locally.
	// Nil keeps standalone/operator probes on the normal public API lifecycle.
	ClientCredentials connect.NetworkClientCredentials
	// Explicit platform-owned local control; nil preserves standalone HTTP.
	ClientControl connect.NetworkClientControl
	// Chooses the edge the tunnel's platform transports dial from the
	// platform's load model (server edgeplacement, connect/MOVE.md §13).
	// Placement happens as the tunnel connects, so a probe still measures
	// through one edge and never follows a move (D15). Nil resolves the
	// platform host.
	PlatformPlacement connect.PlatformPlacement
	// Certificate pins per host: a pinned host must present a chain
	// with one of its pinned keys on the verified path, on top of ordinary
	// WebPKI verification. They are optional -- a host without an entry is
	// verified by WebPKI alone (see HttpClientForHosts). The map is also part
	// of the allowlist (a pinned host may be dialed), so a caller must not hand
	// it hosts the tunnel should not reach: fleetprobe restricts the served set
	// to the hosts a probe dials before it opens a tunnel.
	Pins map[string][]string
	// Full verification-only snapshot for authenticated redirect targets.
	// Unlike Pins this never extends the initial dial allowlist.
	RedirectPins      map[string][]string
	DeviceDescription string
	DeviceSpec        string
	Version           string
	// Optionally bounds the per-contract size
	// ramp for a small probe. Zero preserves the shared transfer defaults.
	// This is a reservation target, not a traffic quota: packet-size floors
	// and the server's admission bounds still apply, and contracts renew.
	ContractReservationByteCount connect.ByteCount
	// Descendant carriers may share an explicitly supplied probe-owner budget.
	// Nil gives this tunnel a fresh independent budget using default values.
	PlatformTransportBudget *connect.PlatformTransportBudget
	// Bounds graceful retirement before strategy/lifecycle cancellation.
	// Close and failed Open still join their owners after that threshold;
	// an expired waiter must not release the probe slot early. Default is 30s.
	CloseTimeout time.Duration
	// Bounds how long the packet pump waits for the multi-client to take one
	// packet from the tun. Zero or negative means 15s.
	PacketSendTimeout time.Duration
	// How long the provider must send nothing before Close takes its flows
	// as ended (see providerReturnDrain). Zero or negative means 1s.
	ReturnQuietInterval time.Duration
	// Bounds that whole wait, for a provider that never goes quiet. It sits
	// inside CloseTimeout. Zero or negative means 5s.
	ReturnDrainTimeout time.Duration
	// How long the provider must send nothing, after the drain, before the
	// derived client is revoked (see providerReturnDrain.acknowledge). It must
	// exceed the longest wait a provider sdk leaves between retransmissions of
	// an unacknowledged return, 8s on every sdk since v2026.8.31. Zero or
	// negative means 10s.
	ReturnAcknowledgeQuietInterval time.Duration
	// Bounds that whole wait, for a provider that keeps returning or whose
	// path does not come back. Zero or negative means 60s.
	ReturnAcknowledgeTimeout time.Duration
	// Optional, one per pass: holds a closed tunnel while its derived client
	// keeps acknowledging, so the wait does not hold the caller. Nil, or an
	// owner that is full or closed, keeps the wait in Close.
	Retirements *Retirements
	// Optional, for a capability measurement in a tunnel of its own
	// (server/capprobe) or a URL turn that measures post-quantum
	// (fleetprobe url_e2e.go). Nil, what every other URL turn and probe
	// tunnel uses, leaves the clients the tunnel generates exactly as they
	// were: end-to-end sessions off, nothing observed, and no wait for key
	// registration.
	CapabilityObservation *CapabilityObservation
}

// Returns CloseTimeout, or its default when unset.
func (self Config) closeTimeout() time.Duration {
	if 0 < self.CloseTimeout {
		return self.CloseTimeout
	}
	return 30 * time.Second
}

// Returns PacketSendTimeout, or its default when unset.
func (self Config) packetSendTimeout() time.Duration {
	if 0 < self.PacketSendTimeout {
		return self.PacketSendTimeout
	}
	return 15 * time.Second
}

// Returns ReturnQuietInterval, or its default when unset.
func (self Config) returnQuietInterval() time.Duration {
	if 0 < self.ReturnQuietInterval {
		return self.ReturnQuietInterval
	}
	return time.Second
}

// Returns ReturnDrainTimeout, or its default when unset.
func (self Config) returnDrainTimeout() time.Duration {
	if 0 < self.ReturnDrainTimeout {
		return self.ReturnDrainTimeout
	}
	return 5 * time.Second
}

// Returns ReturnAcknowledgeQuietInterval, or its default when unset.
func (self Config) returnAcknowledgeQuietInterval() time.Duration {
	if 0 < self.ReturnAcknowledgeQuietInterval {
		return self.ReturnAcknowledgeQuietInterval
	}
	return 10 * time.Second
}

// Returns ReturnAcknowledgeTimeout, or its default when unset.
func (self Config) returnAcknowledgeTimeout() time.Duration {
	if 0 < self.ReturnAcknowledgeTimeout {
		return self.ReturnAcknowledgeTimeout
	}
	return 60 * time.Second
}

// Provider returns that are still arriving when a probe ends.
//
// A provider on SDK v2026.8.31 or later keeps every TCP return it read from an
// origin until the derived client acknowledges it, and keeps retransmitting
// it otherwise; the provider's own TCP flow also replays unacknowledged origin
// bytes until this tunnel's netstack answers. A probe that stops reading early
// or leaves a pooled connection open therefore must not revoke its derived
// client while the provider is still sending: each return arriving at a
// revoked client is bandwidth the provider spends forever.
//
// The receive callback records every provider return. Close waits, with the
// tun, the packet pump and the multi-client all still live, until a whole
// quiet interval passes with no return. Until then each return is
// acknowledged by the derived client, and the live netstack answers it with
// the ACK or RST that ends the provider's flow. The wait is bounded by
// timeout and by Close's own deadline, so a provider that never goes quiet
// only delays teardown.
//
// That drain ends the provider's flows, but a quiet second does not prove
// the provider holds nothing more: a return the receive path refused or the
// network lost is retransmitted only when its resend timer fires, which a
// provider sdk backs off to 8s. So acknowledge keeps the derived client live
// for a longer quiet interval, and only while the provider is in the
// multi-client to return through, before it is revoked (see
// retirement.go).
//
// Safe for concurrent use: observe runs on receive callbacks while one Close
// waits.
type providerReturnDrain struct {
	returnCount              atomic.Uint64
	quietInterval            time.Duration
	timeout                  time.Duration
	acknowledgeQuietInterval time.Duration
	acknowledgeTimeout       time.Duration
	// time.After in production. Tests release each wait at an explicit barrier.
	after func(time.Duration) <-chan time.Time
}

// A drain with nothing recorded yet.
func newProviderReturnDrain(
	quietInterval time.Duration,
	timeout time.Duration,
	acknowledgeQuietInterval time.Duration,
	acknowledgeTimeout time.Duration,
) *providerReturnDrain {
	return &providerReturnDrain{
		quietInterval:            quietInterval,
		timeout:                  timeout,
		acknowledgeQuietInterval: acknowledgeQuietInterval,
		acknowledgeTimeout:       acknowledgeTimeout,
		after:                    time.After,
	}
}

// Records one provider return. It is on the receive path, so it does no more
// than one atomic increment.
func (self *providerReturnDrain) observe() {
	self.returnCount.Add(1)
}

// Returns true once a whole quiet interval, counted from this call, passes
// with no provider return; false when the timeout or ctx ends the wait first,
// or when dataDone closes: a data path the caller already canceled has no live
// destination left to drain for. A return during an interval starts another.
func (self *providerReturnDrain) wait(ctx context.Context, dataDone <-chan struct{}) bool {
	timeout := self.after(self.timeout)
	lastCount := self.returnCount.Load()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-dataDone:
			return false
		case <-timeout:
			return false
		case <-self.after(self.quietInterval):
		}
		count := self.returnCount.Load()
		if count == lastCount {
			return true
		}
		lastCount = count
	}
}

// Hands one packet the tun's stack made to send, which takes it when it
// returns true, and shows dnsWire, nil for none, the packet and whether it was
// taken (url_dns.go). A packet not taken is still the caller's.
func sendTunPacket(packet []byte, send func(packet []byte) bool, dnsWire *providerDnsWire) bool {
	dnsPacket := dnsWire.outbound(packet)
	taken := send(packet)
	dnsWire.outboundDone(dnsPacket, taken)
	return taken
}

// Delivers each provider return to the tun, recording it for the drain first,
// and showing it to dnsWire, nil for none (url_dns.go).
func providerReturnReceiver(write func([]byte) (int, error), returns *providerReturnDrain, dnsWire *providerDnsWire) connect.ReceivePacketFunction {
	return func(source connect.TransferPath, provideMode protocol.ProvideMode, ipPath *connect.IpPath, packet []byte) {
		returns.observe()
		dnsWire.inbound(packet)
		_, _ = write(packet)
	}
}

// The cause (context.Cause) of Tunnel.Lost when the
// tunnel's path to its provider went away while the tunnel was open: the
// pinned provider left the multi-client with nothing added in its place, the
// packet pump's read from the tun failed, or a capability measurement
// tunnel's window client was replaced. A measurement in flight when it
// happens is not a measurement of the provider, and the prober reports it as
// aborted rather than as the failures a dead tunnel produces.
var ErrTunnelLost = errors.New("providertunnel: the tunnel's path to the provider is gone")

// Lost's cause once the tunnel has been closed on purpose.
var ErrTunnelClosed = errors.New("providertunnel: the tunnel was closed")

// Joined to ErrTunnelLost in Lost's cause when a capability measurement
// tunnel's window client was replaced (watchCapabilityWindowClient).
var ErrTunnelClientReplaced = errors.New("providertunnel: the window's client was replaced")

// Negative reservation targets are malformed, not a request for defaults.
var ErrContractReservation = errors.New("providertunnel: contract reservation byte count must not be negative")

// Returned for any http:// request made through a
// tunnel client. The allowlist and the certificate pins live in
// DialTLSContext, which only https traffic reaches; a plain-http request
// would ride the raw tunnel dialer in cleartext, forgeable by the very
// provider being measured.
var ErrPlainHttpRefused = errors.New("providertunnel: plain http refused; only https, which the allowlist and pin check cover, may traverse the tunnel")

// Builds the gvisor tun Open routes through. It is a var, and takes
// the resolver settings explicitly rather than reaching for them itself, so a
// test can observe exactly what Open asks for -- see
// TestOpenUsesInTunnelOnlyDnsResolution. Reverting to
// connect.CreateTunWithDefaults (the off-tunnel-DNS default, see
// inTunnelOnlyDnsResolverSettings) would bypass this seam entirely and fail
// that test rather than silently reintroducing the leak. dohResult, nil for
// none, is told the server that delivered each answer of the tun's own DNS
// over HTTPS cache (url_dns.go).
var createTun = func(ctx context.Context, resolver *connect.DnsResolverSettings, dohResult providerDohResultCallback) (*connect.Tun, error) {
	return connect.CreateTunWithResolver(ctx, ipv4TunSettings(dohResult), resolver)
}

// The settings createTun builds its tun with.
func ipv4TunSettings(dohResult providerDohResultCallback) *connect.TunSettings {
	settings := connect.DefaultTunSettings()
	// Main's inner data-center routing is ipv4-only independently of the
	// shared 1280-byte packet/link mtu. Keep this owner policy separate
	// from the public/control-plane address family.
	server.CapServerTunIPv4(settings)
	settings.DohSettings = providerTunDohSettings(settings, dohResult)
	return settings
}

// The settings of a tun's own DNS over HTTPS cache, the ones it builds the
// cache with when it has none (connect Tun.buildDohCache), telling dohResult
// the server that delivered each answer; what settings already has when
// dohResult is nil.
func providerTunDohSettings(settings *connect.TunSettings, dohResult providerDohResultCallback) *connect.DohSettings {
	if dohResult == nil {
		return settings.DohSettings
	}
	dohSettings := connect.DefaultDohSettings()
	if settings.DohSettings != nil {
		copied := *settings.DohSettings
		dohSettings = &copied
	}
	dohSettings.DohResultCallback = dohResult
	return dohSettings
}

// Builds the dual-stack tun of a tunnel whose provider advertises IPv6, a
// seam like createTun. The packet path to a fixed provider is the provider's
// own: the multi-client hands a fixed destination every flow whatever its
// family (connect multiClientChannel.supportsIpVersion), the platform relays
// inner packets without reading them, and the provider's NAT dials a v6
// destination with a v6 socket of its host, as it does for any user's v6
// flow (connect/IPV6.md §2, C1). The link keeps the shared 1280-byte mtu,
// which is IPv6's minimum, so the tun carries IPv6 (connect Tun.Ipv6Enabled).
// Nothing but a URL request forced to IPv6 opens a v6 socket on it: its DNS
// keeps to IPv4 (providerResolverForFamily) and every other request resolves
// IPv4 alone (providerUrlRequestFamily).
var createDualStackTun = func(ctx context.Context, resolver *connect.DnsResolverSettings, dohResult providerDohResultCallback) (*connect.Tun, error) {
	return connect.CreateTunWithResolver(ctx, dualStackTunSettings(dohResult), resolver)
}

// The settings createDualStackTun builds its tun with.
func dualStackTunSettings(dohResult providerDohResultCallback) *connect.TunSettings {
	settings := connect.DefaultTunSettings()
	settings.Mtu = min(settings.Mtu, connect.DefaultMtu)
	settings.DisableIpv6 = false
	settings.DohSettings = providerTunDohSettings(settings, dohResult)
	return settings
}

// The tun of a tunnel to a provider of the family: dual-stack when it
// advertises IPv6, the IPv4-only server tun otherwise. Its resolver cache
// tells dohResult, nil for none, the server that delivered each answer.
func createProviderTun(ctx context.Context, resolver *connect.DnsResolverSettings, family connect.IpFamily, dohResult providerDohResultCallback) (*connect.Tun, error) {
	if family.SupportsIpv6() {
		return createDualStackTun(ctx, resolver, dohResult)
	}
	return createTun(ctx, resolver, dohResult)
}

// The resolver of a dual-stack tunnel keeps to one family's servers: IPv4's
// when the provider advertises IPv4, so a dual-stack provider's DNS rides the
// same IPv4 path it always did and only the URL's own request is IPv6, and
// IPv6's for a provider that advertises IPv6 alone. Answers of every record
// type come back either way; only the servers' family is chosen. A tunnel
// whose provider does not advertise IPv6 keeps its settings: its IPv4-only
// tun already leaves its IPv6 servers out (connect Tun.buildDohCache).
func providerResolverForFamily(resolver *connect.DnsResolverSettings, family connect.IpFamily) *connect.DnsResolverSettings {
	if resolver == nil || !family.SupportsIpv6() {
		return resolver
	}
	copy := *resolver
	keep := 4
	if !family.SupportsIpv4() {
		keep = 6
	}
	if keep == 4 {
		copy.RemoteDohUrlsIpv6, copy.RemoteDnsIpv6 = nil, nil
		copy.RemoteDohUrlsIpv4 = slices.Clone(resolver.RemoteDohUrlsIpv4)
		copy.RemoteDnsIpv4 = slices.Clone(resolver.RemoteDnsIpv4)
	} else {
		copy.RemoteDohUrlsIpv4, copy.RemoteDnsIpv4 = nil, nil
		copy.RemoteDohUrlsIpv6 = slices.Clone(resolver.RemoteDohUrlsIpv6)
		copy.RemoteDnsIpv6 = slices.Clone(resolver.RemoteDnsIpv6)
	}
	if resolver.DohServerHostAddrs != nil {
		copy.DohServerHostAddrs = map[string][]string{}
		for host, addrs := range resolver.DohServerHostAddrs {
			for _, value := range addrs {
				if addr, err := netip.ParseAddr(value); err == nil && addressFamily(addr) == keep {
					copy.DohServerHostAddrs[host] = append(copy.DohServerHostAddrs[host], value)
				}
			}
		}
	}
	if resolver.TlsConfig != nil {
		copy.TlsConfig = resolver.TlsConfig.Clone()
	}
	return &copy
}

// The control-plane strategy is a seam so the Open-path test can prove every
// provider tunnel gets its own strategy from the IPv4-only constructor.
var newControlplaneClientStrategy = controlplane.NewClientStrategy

// Tests observe the actual generator settings without starting a provider.
var newApiMultiClientGenerator = connect.NewApiMultiClientGenerator

// The fixed-provider tunnel is itself the instrument used by the outer
// egress-health probe. Running RemoteUserNatMultiClient's ordinary
// background provider-qualification sweep inside it asks a second, unrelated
// set of health questions through every short-lived probe tunnel. Those nested
// probes cannot affect the outer verdict, but they multiply traffic and emit
// transition/failure telemetry that looks like another failing workload.
// Start from the shared defaults so every transport behavior stays aligned,
// and disable only the redundant inner authority.
func providerTunnelMultiClientSettings() *connect.MultiClientSettings {
	return providerTunnelMultiClientSettingsForConfig(Config{})
}

func providerTunnelMultiClientSettingsForConfig(cfg Config) *connect.MultiClientSettings {
	settings := connect.DefaultMultiClientSettings()
	settings.ProviderProbe = false
	settings.DataOnlyProviderProbe = cfg.DataOnlyProbe
	// A probe tunnel lives for one bounded measurement, so its re-dial of
	// the probed provider keeps the measured cadence instead of the paced
	// re-dial a long-lived fixed window uses. A capability measurement paces
	// it at about its own timeout instead.
	settings.FixedDestinationRetryMin = 0
	cfg.CapabilityObservation.paceRedial(settings)
	// A probe measures what the provider can carry, so its connections ask for
	// their whole window from the start. The gentle start of a user's download
	// lets a connection have on the way only what it received so far, and a
	// transfer that ends within a few round trips would then be timed by its
	// round trips, not by the provider.
	settings.DownloadStartWindowByteCount = 0
	// A probe's derived client runs on a platform host, so connect's rule for
	// hosted clients applies: no direct connection, whose setup shows the
	// provider the host's addresses and lets it tell a probe from a user. A
	// direct stream also outlives the measurement. When the window closes, the
	// provider re-offers it to the derived client being revoked, and retries
	// that offer against an inactive destination until its ack timeout.
	allowDirect := false
	settings.OverrideAllowDirect = &allowDirect
	// the probe's own packets keep the verdicts they had under the Network
	// relationship (providerTunnelRelationship)
	settings.SecurityPolicyGenerator = newProviderTunnelSecurityPolicy
	return settings
}

// The tunnel's relationship to the provider it probes: a public exit of
// another network, as it is to the user windows a probe stands for (sdk
// device_local.go), never a same-network peer.
//
// The tunnel used to declare the Network relationship, copied from the
// proxy's socks construction. connect reads that as the app's explicit choice
// of a trusted same-network peer (NetworkPeerDestination), so every send of
// the window client was a network-peer send, whose sequence requests its next
// contract the moment it takes one (successorContractEagerForKey). A probe
// never fills its opening 1 MiB contract (on Main on 12-16 the largest carried
// 74 KB), so every probe opened a second contract of 32.75 MiB and closed it
// unused: half of the prober's origin contracts, about 5.6M a day. Under the
// Public relationship the successor is requested once the contract is
// projected to run out (ContractPrefetchLeadTime), as for every user window.
//
// The contracts never depended on it: the platform signs each one for the
// provider's own provide mode, and a probe and its provider are in different
// networks.
const providerTunnelRelationship = protocol.ProvideMode_Public

// The security policy of the tunnel's multi-client: connect's default policy,
// with the probe's own packets inspected under the Network relationship.
//
// connect inspects a send under the relationship of the multi-client
// (egressRelationship), and under the Network relationship it allows every
// packet without the public rules. A probe measures the provider's egress and
// the provider applies its own public rules, so the probe's packets keep
// exactly that verdict now that the tunnel's relationship is Public
// (providerTunnelRelationship): what reaches the provider, and so every
// measurement, is unchanged. Returns are inspected as before, under the
// provide mode of the contract they arrive on.
//
// connect drives a policy of another package through the public
// SecurityPolicy methods alone. Safe for concurrent use as the default policy
// is.
type providerTunnelSecurityPolicy struct {
	connect.SecurityPolicy
}

func newProviderTunnelSecurityPolicy(ctx context.Context, stats *connect.SecurityPolicyStatsCollector) connect.SecurityPolicy {
	return &providerTunnelSecurityPolicy{
		SecurityPolicy: connect.DefaultSecurityPolicyWithStats(ctx, stats),
	}
}

// Inspects a probe packet as the Network relationship always did, whatever
// relationship connect passes.
func (self *providerTunnelSecurityPolicy) InspectEgress(_ protocol.ProvideMode, ipPath *connect.IpPath, payload []byte) (connect.SecurityPolicyResult, error) {
	return self.SecurityPolicy.InspectEgress(protocol.ProvideMode_Network, ipPath, payload)
}

// newProviderTunnelClientSettings builds the settings of each client the
// tunnel generates. It is a variable so a test can keep WebRTC candidate
// gathering on this machine; production never replaces it.
var newProviderTunnelClientSettings = providerTunnelClientSettings

// Each generated client owns fresh settings. Full and bandwidth probes leave
// the reservation target unset and retain the shared contract ramp.
func providerTunnelClientSettings(reservationByteCount connect.ByteCount) *connect.ClientSettings {
	settings := connect.DefaultClientSettings()
	if 0 < reservationByteCount {
		contracts := settings.ContractManagerSettings
		contracts.InitialContractTransferByteCount = min(contracts.InitialContractTransferByteCount, reservationByteCount)
		contracts.InitialNetworkPeerContractTransferByteCount = min(contracts.InitialNetworkPeerContractTransferByteCount, reservationByteCount)
		contracts.StandardContractTransferByteCount = min(contracts.StandardContractTransferByteCount, reservationByteCount)
	}
	return settings
}

// Keeps a generated client's identity key local when nothing reads it, for a
// tunnel whose Config opts in with KeepClientKeysLocal.
//
// Every URL probe mints a derived client with a fresh key, and each key the
// client published became a permanent signed registration: one
// st_client_key_history row plus its evidence blobs, the largest share of the
// table's growth on 2026-10-14. A URL tunnel's client never uses its key.
// Encryption is off, so it signs no certificate or identity proof for a
// provider to verify. It has no close-report domain, so it signs no original
// close report. It does not wait for registration. Contract creation, the
// provider's admission (an HMAC under the provide secret) and settlement
// (acked byte counts) do not read client keys.
//
// A client that can use its key keeps publishing: any session mode, a
// required registration (a capability measurement's opportunistic clients)
// or a close-report domain. So this runs after every other change to the
// generated settings. A reader that appears later, such as a post-quantum
// profile raising the sessions, makes connect log an error and publish anyway.
func skipUnreadClientKeyPublication(settings *connect.ClientSettings) {
	if settings.ClientKeyRegistrationRequired {
		return
	}
	if settings.EncryptionSettings != nil && settings.EncryptionSettings.Mode != connect.EncryptionModeOff {
		return
	}
	if settings.ContractManagerSettings != nil && settings.ContractManagerSettings.CloseReportDomainHash != ([32]byte{}) {
		return
	}
	settings.SkipClientKeyPublication = true
}

// A read failure while the tunnel is live makes the data path silently stop,
// so it must remain visible. Tunnel.Close cancels this same context before it
// closes the tun, however, and Tun.Read then returns its ordinary terminal
// "Done" error. That lifecycle completion is not a failed connection and is
// deliberately silent.
func reportTunReadError(ctx context.Context, err error, print func(...any)) {
	if ctx.Err() == nil {
		print("providertunnel: tun read error:", err)
	}
}

// Returns DNS resolver settings under which
// every name the tunnel resolves is resolved through the tunnel, encrypted.
//
// This exists because connect.CreateTunWithDefaults (and CreateTun, which
// passes a nil resolver) inherits connect.DefaultDnsResolverSettings, whose
// EnableLocalDns is true: when in-tunnel DoH produces nothing within its
// budget -- a flaky provider, a provider that blocks 1.1.1.1:443, or simply a
// tunnel that has not finished coming up -- DohCache.resolve falls back to a
// plaintext port-53 query issued from the host's dialer. The TCP connection
// that follows still egresses through the tunnel, so the measurement stays
// correct, but the prober's own server IP has just asked a public resolver,
// in the clear, for a destination it is probing through a provider. This
// operator tool must never emit a packet to (or about) a probe destination
// from its own address, so it fails closed instead: a probe that cannot
// resolve in-tunnel fails and is retried.
//
// This mirrors connect's own DefaultUpgradeMuxSettings
// (connect/ip_mux_upgrade.go), which disables the same toggles for the same
// reason ("would resolve off-tunnel or in the clear"). Every Enable* toggle
// other than EnableRemoteDoh is left false, and the Local* server lists are
// left empty so that even a future connect default or an accidental toggle
// flip has no host-side resolver to reach for. RemoteDns* is carried: it is
// the one permitted plaintext use, resolving a hostname-form DoH server
// through the tunnel, and it stays inside the tunnel (see DohCache.resolve).
func inTunnelOnlyDnsResolverSettings() *connect.DnsResolverSettings {
	base := connect.DefaultDnsResolverSettings()
	return &connect.DnsResolverSettings{
		EnableRemoteDoh:   true,
		RemoteDohUrlsIpv4: base.RemoteDohUrlsIpv4,
		RemoteDohUrlsIpv6: base.RemoteDohUrlsIpv6,
		RemoteDnsIpv4:     base.RemoteDnsIpv4,
		RemoteDnsIpv6:     base.RemoteDnsIpv6,
	}
}

// A live data path pinned to exactly one provider. Every connection
// dialed through it egresses from that provider.
type Tunnel struct {
	cancelData      context.CancelFunc
	dataDone        <-chan struct{}
	cancelLifecycle context.CancelFunc
	// The caller's context, which no longer ends the tunnel; Close only
	// reads whether it ended first, to label the retirement.
	callerDone <-chan struct{}
	tun        *connect.Tun
	// Resolves URL targets in a race with the tun's own cache, or nil
	// (providerDnsResolvers).
	raceDohCache   *connect.DohCache
	returns        *providerReturnDrain
	multiClient    *connect.RemoteUserNatMultiClient
	generator      *connect.ApiMultiClientGenerator
	clientStrategy *connect.ClientStrategy
	pumpDone       <-chan struct{}
	pins           map[string][]string
	redirectPins   map[string][]string
	// Ends when the path to the provider goes away while the tunnel is
	// open, or when it is closed; lose sets why. unwatch stops the
	// multi-client subscription that watches for the provider leaving.
	lost    context.Context
	lose    context.CancelCauseFunc
	unwatch func()
	// Set when a second client took the window of a tunnel that keeps
	// running on a replacement (CapabilityObservation.KeepTunnelOnReplacement).
	clientReplaced *atomic.Bool
	// The hold on the tunnel's first sends, given to the URL phase that makes
	// them; nil for a tunnel whose clients hold nothing.
	firstSends *providerFirstSendsHold
	// The turn's observation of a longer DNS limit, nil for most (Config).
	dnsLongLimit *UrlDnsLongLimit
	// Whether the provider ever joined the multi-client, and the
	// unsubscribe of the callback that records it.
	providerAdded *atomic.Bool
	unwatchAdded  func()
	// Whether the multi-client ever took a packet of the tunnel's to send:
	// a provider holds a return for the derived client only for a flow the
	// tunnel opened through it. A capability measurement sends none.
	packetSent      *atomic.Bool
	retirements     *Retirements
	closeTimeout    time.Duration
	closeOnce       sync.Once
	closeErr        error
	dnsObservations *DnsObservations
	registration    *providerRegistrationState
	setup           *providerSetupState
	unwatchSetup    func()

	// The evidence of the URL requests' DNS phases (url_dns.go): the packets
	// to the resolvers' servers; the servers that delivered each resolver's
	// answers, and whether each asks its servers over plain DNS alone, the
	// racing resolver's nil and false for none.
	dnsWire        *providerDnsWire
	dnsAnswers     *providerUrlDnsAnswers
	dnsPlain       bool
	raceDnsAnswers *providerUrlDnsAnswers
	raceDnsPlain   bool
}

// An owner whose retirement Close joins.
type closeAndWaiter interface {
	CloseAndWait(context.Context) error
}

// Builds a tunnel that routes exclusively through providerClientId.
// It mirrors the proven construction in urnetwork/proxy socks/main.go: an api
// multiclient generator pinned to one ProviderSpec, a gvisor tun, and a packet
// pump in both directions.
func Open(ctx context.Context, cfg Config, providerClientId connect.Id) (*Tunnel, error) {
	if cfg.ContractReservationByteCount < 0 {
		return nil, ErrContractReservation
	}
	if err := cfg.CapabilityObservation.validate(); err != nil {
		return nil, err
	}
	resolver, raceResolver, err := providerDnsResolvers(cfg)
	if err != nil {
		return nil, err
	}
	family := cfg.ProviderIpFamily.Normalize()
	// both resolvers keep to the provider's family's servers, the regional
	// recommendation that races the tunnel's own included
	resolver = providerResolverForFamily(resolver, family)
	raceResolver = providerResolverForFamily(raceResolver, family)
	// the evidence of the URL requests' DNS phases (url_dns.go): what the
	// tunnel's packets and caches show of the resolvers' servers
	dnsWire := newProviderDnsWire(providerDnsServerPlains(resolver, raceResolver))
	dnsAnswers := newProviderUrlDnsAnswers(resolver)
	var raceDnsAnswers *providerUrlDnsAnswers
	if raceResolver != nil {
		raceDnsAnswers = newProviderUrlDnsAnswers(raceResolver)
	}

	// The packet path and the control-plane lifecycle have separate child
	// contexts. Close must stop Tun traffic first, while keeping the API and
	// ClientStrategy alive long enough to retire the short-lived derived
	// network client. A single shared cancellation edge made every final
	// remove-client request start on an already-canceled strategy.
	//
	// Neither follows the caller's cancellation: only Close ends them, and
	// every owner closes its tunnel. A pass canceled by a deploy, a shutdown or
	// its deadline used to cancel the data path under every open tunnel, so
	// Close found nothing left to acknowledge the provider's returns with and
	// revoked the derived client while the provider still held them.
	lifecycleCtx, cancelLifecycle := context.WithCancel(context.WithoutCancel(ctx))
	lifecycleCtx = connect.WithAuthNetworkClientObservations(lifecycleCtx, cfg.AuthObservations)
	dataCtx, cancelData := context.WithCancel(lifecycleCtx)
	clientStrategy := newControlplaneClientStrategy(lifecycleCtx)
	transportBudget := cfg.PlatformTransportBudget
	if transportBudget == nil {
		// Copy limits, never mutable ownership, from default settings. The
		// same private root follows every window and replacement of this tunnel.
		limits := connect.DefaultPlatformTransportSettings().PlatformTransportBudget.Stats()
		transportBudget = connect.NewPlatformTransportBudget(limits.TotalByteCount, limits.MaxTransportCount)
	}
	generatorSettings := connect.DefaultApiMultiClientGeneratorSettings()
	generatorSettings.ClientCredentials = cfg.ClientCredentials
	generatorSettings.ClientControl = cfg.ClientControl
	generatorSettings.ControlTelemetryProbe = true
	// Each probe identity is retired with its exact residency at teardown,
	// never parked for a later attempt.
	generatorSettings.ReuseFixedDestinationIdentities = false
	generatorSettings.PlatformTransportSettingsGenerator = func() *connect.PlatformTransportSettings {
		settings := connect.DefaultPlatformTransportSettings()
		settings.PlatformTransportBudget = transportBudget
		// A probe measures the provider it reaches through the edge it lands
		// on, so it never follows the platform's connection moves
		// (connect/MOVE.md D15). Without the capability it gets no advisory
		// move, and a drain migrates it by name.
		settings.EnableMove = false
		// the edge it lands on is the one the load model chooses (MOVE.md §13)
		settings.Placement = cfg.PlatformPlacement
		return settings
	}

	// A provider that never joined the multi-client was never sent a contract
	// and holds no return for the derived client; a client generated after one
	// joined replaces it (CapabilityObservation.apply). Set by
	// watchProviderAdded once the multi-client exists.
	providerAdded := &atomic.Bool{}

	generator := newApiMultiClientGenerator(
		lifecycleCtx,
		[]*connect.ProviderSpec{
			{ClientId: &providerClientId},
		},
		clientStrategy,
		// exclude self
		[]connect.Id{cfg.ClientId},
		cfg.ApiUrl,
		cfg.ByJwt,
		cfg.PlatformUrl,
		cfg.DeviceDescription,
		cfg.DeviceSpec,
		cfg.Version,
		&cfg.ClientId,
		func() *connect.ClientSettings {
			settings := newProviderTunnelClientSettings(cfg.ContractReservationByteCount)
			// nil for every tunnel but a capability measurement's
			cfg.CapabilityObservation.apply(settings, providerAdded.Load())
			// last, after every other change to the settings
			if cfg.KeepClientKeysLocal {
				skipUnreadClientKeyPublication(settings)
			}
			return settings
		},
		generatorSettings,
	)

	// Do not hoist the TUN or its DoH cache to the Taskworker pass: every full
	// and blackhole provider probe needs an independently owned DNS cache and
	// admission state. The constructor creates that cache for this TUN alone.
	tun, err := createProviderTun(dataCtx, resolver, family, dnsAnswers.observe)
	if err != nil {
		cancelData()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), cfg.closeTimeout())
		defer closeCancel()
		closeErr := generator.CloseAndWait(closeCtx)
		clientStrategy.Close()
		cancelLifecycle()
		if closeCtx.Err() != nil {
			closeErr = errors.Join(closeErr, generator.CloseAndWait(context.Background()))
		}
		return nil, errors.Join(
			fmt.Errorf("create tun: %w", err),
			wrapCloseError("generator", closeErr),
		)
	}

	// the resolver whose lookups race the tun's own (providerDnsResolvers),
	// owned by this tunnel alone and closed with the tun's
	var raceDohCache *connect.DohCache
	if raceResolver != nil {
		raceDohCache = newRaceDohCache(tun, raceResolver, raceDnsAnswers.observe)
	}

	registration := &providerRegistrationState{}
	setup := newProviderSetupState(cfg.SetupObservations, providerClientId)
	multiClientSettings := providerTunnelMultiClientSettingsForConfig(cfg)
	multiClientSettings.InitialPingObservations = cfg.InitialPingObservations
	returns := newProviderReturnDrain(
		cfg.returnQuietInterval(),
		cfg.returnDrainTimeout(),
		cfg.returnAcknowledgeQuietInterval(),
		cfg.returnAcknowledgeTimeout(),
	)
	multiClient := connect.NewRemoteUserNatMultiClient(
		dataCtx,
		&providerRegistrationGenerator{ApiMultiClientGenerator: generator, registration: registration, setup: setup},
		providerReturnReceiver(tun.Write, returns, dnsWire),
		providerTunnelRelationship,
		multiClientSettings,
	)
	unwatchAdded := watchProviderAdded(multiClient.Monitor(), providerAdded)

	// Independent of every other context here on purpose: it must outlive a
	// read failure to say why, and it is ended by Close, not by the caller's
	// ctx -- the caller ending is its own signal, not the tunnel's loss.
	lost, lose := context.WithCancelCause(context.Background())
	clientReplaced := &atomic.Bool{}
	unwatch := watchTunnelPath(multiClient.Monitor(), lose, cfg.CapabilityObservation, clientReplaced)
	unwatchSetup := setup.watch(multiClient.Monitor())

	// pump tun -> provider
	source := connect.SourceId(cfg.ClientId)
	packetSendTimeout := cfg.packetSendTimeout()
	sendPacket := func(packet []byte) bool {
		return multiClient.SendPacket(source, protocol.ProvideMode_Network, packet, packetSendTimeout)
	}
	pumpDone := make(chan struct{})
	packetSent := &atomic.Bool{}
	go func() {
		defer close(pumpDone)
		for {
			packet, err := tun.Read()
			if err != nil {
				pumpStopped(dataCtx, err, lose)
				reportTunReadError(dataCtx, err, log.Println)
				return
			}
			if !sendTunPacket(packet, sendPacket, dnsWire) {
				// Rejection leaves the Tun.Read packet owned by this pump.
				connect.MessagePoolReturn(packet)
			} else if !packetSent.Load() {
				packetSent.Store(true)
			}
		}
	}()

	// The pin map is copied, not aliased: a caller that mutates its own map
	// after Open -- the cmd layer refreshes pins on a timer -- would otherwise
	// race the per-dial reads in DialTLSContext. The cmd layer already hands
	// over a fresh copy per Open, so this makes the package safe by
	// construction rather than by the caller remembering.
	pins := make(map[string][]string, len(cfg.Pins))
	for host, allowed := range cfg.Pins {
		pins[host] = append([]string(nil), allowed...)
	}
	redirectPins := make(map[string][]string, len(cfg.RedirectPins))
	for host, allowed := range cfg.RedirectPins {
		redirectPins[host] = append([]string(nil), allowed...)
	}

	return &Tunnel{
		cancelData:      cancelData,
		dataDone:        dataCtx.Done(),
		cancelLifecycle: cancelLifecycle,
		callerDone:      ctx.Done(),
		tun:             tun,
		raceDohCache:    raceDohCache,
		dnsWire:         dnsWire,
		dnsAnswers:      dnsAnswers,
		raceDnsAnswers:  raceDnsAnswers,
		dnsPlain:        providerDnsPlain(resolver),
		raceDnsPlain:    providerDnsPlain(raceResolver),
		returns:         returns,
		multiClient:     multiClient,
		generator:       generator,
		clientStrategy:  clientStrategy,
		pumpDone:        pumpDone,
		pins:            pins,
		redirectPins:    redirectPins,
		lost:            lost,
		lose:            lose,
		unwatch:         unwatch,
		clientReplaced:  clientReplaced,
		firstSends:      newProviderFirstSendsHold(cfg.CapabilityObservation),
		dnsLongLimit:    cfg.DnsLongLimit,
		providerAdded:   providerAdded,
		unwatchAdded:    unwatchAdded,
		packetSent:      packetSent,
		retirements:     cfg.Retirements,
		closeTimeout:    cfg.closeTimeout(),
		dnsObservations: cfg.DnsObservations,
		registration:    registration,
		setup:           setup,
		unwatchSetup:    unwatchSetup,
	}, nil
}

// Whether a second client took the window of a tunnel whose capability
// observation keeps the tunnel on a replacement (KeepTunnelOnReplacement):
// what its recorder holds since may come from either client. Always false
// for every other tunnel, whose replacement ends it instead (Lost).
func (self *Tunnel) ClientReplaced() bool {
	return self.clientReplaced.Load()
}

// Returns a context that is done once the tunnel's path to its provider is
// gone for good while the tunnel is open -- context.Cause says why, wrapping
// ErrTunnelLost, and ErrTunnelClientReplaced too when a capability
// measurement tunnel's window client was replaced -- and once the tunnel is
// closed, with ErrTunnelClosed. A probe's egresshealth.Path
// reports it as the current client's loss signal, so a run or check whose
// tunnel dies part-way re-creates it for the loads it had not finished,
// instead of failing them: a provider that disconnected mid-run did not refuse
// the sites the run had not reached yet.
func (self *Tunnel) Lost() context.Context {
	return self.lost
}

// Ends lost when the tunnel's provider, once added to the
// multi-client, is no longer added at all -- it disconnected, or its window
// client was reaped as dead -- and returns the unsubscribe.
//
// "No provider added" rather than any one removal, because a client past its
// lifetime is replaced make-before-break: the new client is added while the
// old one drains, so an ordinary rotation never empties the set. An empty set
// after the provider was up is the path going away. It is permanent for this
// tunnel even if the provider comes back a moment later: whatever a run
// measured across the gap is not a measurement of the exit, and re-running it
// costs less than charging a provider for a reconnect.
//
// A provider that never gets added at all is not a loss: the tunnel never had
// a path, and every load failing is then exactly what it looks like.
//
// The monitor delivers callbacks on a worker of their own, never under its
// state lock, so reading the current events from inside one is safe.
func watchProviderPath(monitor connect.MultiClientMonitor, lose context.CancelCauseFunc) func() {
	var wasAdded atomic.Bool
	return monitor.AddMonitorEventCallback(func(_ *connect.WindowExpandEvent, events map[connect.Id]*connect.ProviderEvent, _ bool) {
		// Diffs may coalesce Added into Removed before this observer runs.
		// Removed is emitted only for a client that occupied the live window;
		// evaluation failures and declined candidates do not prove a path.
		for _, event := range events {
			if event != nil && (event.State.IsActive() || event.State == connect.ProviderStateRemoved) {
				wasAdded.Store(true)
			}
		}
		// A live replacement still outranks an older delivered removal.
		for _, event := range monitor.ProviderEvents() {
			if event.State.IsActive() {
				wasAdded.Store(true)
				return
			}
		}
		if wasAdded.Load() {
			lose(fmt.Errorf("%w: the provider left the multi-client and nothing was added in its place", ErrTunnelLost))
		}
	})
}

// Ends lost when the tunnel's path to its provider goes away
// (watchProviderPath) and, for a tunnel with a capability observation, acts
// when its window client is replaced (watchCapabilityWindowClient): ends lost
// too, or, for an observation that keeps the tunnel on a replacement, sets
// clientReplaced. Returns the unsubscribe of every watcher it added.
func watchTunnelPath(monitor connect.MultiClientMonitor, lose context.CancelCauseFunc, observation *CapabilityObservation, clientReplaced *atomic.Bool) func() {
	unwatchPath := watchProviderPath(monitor, lose)
	if observation == nil {
		return unwatchPath
	}
	replace := func() {
		lose(fmt.Errorf("%w: %w", ErrTunnelLost, ErrTunnelClientReplaced))
	}
	if observation.KeepTunnelOnReplacement {
		replace = func() {
			clientReplaced.Store(true)
		}
	}
	unwatchClient := watchCapabilityWindowClient(monitor, replace)
	return func() {
		unwatchPath()
		unwatchClient()
	}
}

// Calls replace once, when a second client takes a capability observation
// tunnel's window: a replacement added before the first client leaves, or
// after it. Returns the unsubscribe.
//
// The pinned provider's window holds one client at a time, and the
// observation's recorder merges what every client recorded. After a
// replacement, the first attempt and the first acknowledgement it reads
// belong to a client that is leaving or gone, and the new client's
// ClientHello would be read against an establishment window that began
// before it was sent: the provider could be read as having no responder
// while the new ClientHello is still within its own window. So the
// capability probe's measurement ends there, with what it has, and a URL
// turn reads its session as unmeasured. A candidate that never got into the
// window is no replacement. The first client leaving with nothing in its
// place is watchProviderPath's loss.
func watchCapabilityWindowClient(monitor connect.MultiClientMonitor, replace func()) func() {
	var stateLock sync.Mutex
	var windowClientId *connect.Id
	replaced := false
	return monitor.AddMonitorEventCallback(func(_ *connect.WindowExpandEvent, events map[connect.Id]*connect.ProviderEvent, _ bool) {
		replacedNow := func() bool {
			stateLock.Lock()
			defer stateLock.Unlock()
			if replaced {
				return false
			}
			for clientId, event := range events {
				// Removed is emitted only for a client that was in the
				// window, so a coalesced Added still counts
				if event == nil || !(event.State.IsActive() || event.State == connect.ProviderStateRemoved) {
					continue
				}
				if windowClientId == nil {
					windowClientId = &clientId
				} else if *windowClientId != clientId {
					replaced = true
				}
			}
			return replaced
		}()
		if replacedNow {
			replace()
		}
	})
}

// Ends lost when the packet pump's read fails while the tunnel is
// still live: nothing more can reach the provider. A read that fails because
// Close canceled the data path first is teardown, not a loss.
func pumpStopped(dataCtx context.Context, err error, lose context.CancelCauseFunc) {
	if dataCtx.Err() == nil {
		lose(fmt.Errorf("%w: the packet pump's tun read failed: %w", ErrTunnelLost, err))
	}
}

// Returns a client whose every connection is dialed through the
// tunnel, with the configured certificate pins applied. Only the pinned hosts
// may be reached.
func (self *Tunnel) HttpClient(timeout time.Duration) *http.Client {
	return self.HttpClientForHosts(timeout, nil)
}

// Returns the HttpClient client widened by a set of additional hosts that
// are allowed without a certificate pin. The pinned hosts stay pinned exactly
// as before; extraHosts are reached under ordinary WebPKI chain verification
// (the same verification crypto/tls does for any https client -- MinVersion
// TLS 1.2, ServerName set, InsecureSkipVerify never set anywhere in this
// package).
//
// This exists for the egress-health probe (see egresshealth/), which checks
// that a provider carries traffic to a random sample of ~140 well-known
// internet destinations -- the built-in table or the server's pool. No fixed
// echo or bandwidth target is fetched. Those hosts are reached unpinned
// unless the server serves a pin for one, and the reason is that pinning them
// by default would make the signal worse, not better:
//
//   - The threat pinning defends against here is a provider forging a result.
//     Forging a pass requires presenting a chain-valid
//     certificate for cloudflare-dns.com, www.amazon.com or the operator's own
//     api host -- i.e. compromising or mis-issuing from a public CA. A
//     provider cannot do that by being on the path, which is the capability
//     actually in question.
//
//   - Pinning ~140 additional hosts, whose leaves rotate on ~140 independent
//     schedules, would turn every routine certificate rotation into a
//     pin-mismatch failure. That failure would be indistinguishable, in the
//     recorded result, from the provider blackholing the destination -- the
//     exact fault this probe exists to detect. A maintenance chore that
//     manufactures false accusations against providers is worse than the
//     residual risk it removes.
//
// A host the server does serve a pin for keeps it: extraHosts never unpins a
// pinned host. The allowlist itself is preserved: a host that is neither
// pinned nor in extraHosts is still refused outright by DialTLSContext, so
// this widens the closed set rather than opening it.
func (self *Tunnel) HttpClientForHosts(timeout time.Duration, extraHosts []string) *http.Client {
	// the race's lookups race the tun's own in every wave (waveQuery)
	var race *providerUrlDnsRace
	if self.raceDohCache != nil {
		race = &providerUrlDnsRace{
			query:   self.raceDohCache.QueryResult,
			plain:   self.raceDnsPlain,
			answers: self.raceDnsAnswers,
		}
	}
	resolver := &providerUrlResolver{
		waitRoute: func(ctx context.Context) error {
			return waitProviderRoute(ctx, self.lost, self.multiClient.Monitor())
		},
		query:               self.tun.DohCache().QueryResult,
		queryPlain:          self.dnsPlain,
		answers:             self.dnsAnswers,
		dnsWire:             self.dnsWire,
		race:                race,
		dial:                self.tun.DialResolvedContext,
		observations:        self.dnsObservations,
		contractUnavailable: self.multiClient.ProviderContractAcquisitionUnavailable,
		routeState: func() dnsRouteSnapshot {
			window, providers := self.multiClient.Monitor().Events()
			return dnsRouteFromMonitor(self.lost, window, providers)
		},
		phases:     defaultProviderUrlPhaseSettings(),
		firstSends: self.firstSends,

		dnsLongLimit: self.dnsLongLimit,
	}
	client := httpClientOverDialerWithResolver(self.tun.DialContext, resolver, self.pins, extraHosts, timeout)
	client.Transport.(*providerHttpTransport).registration = self.registration
	client.Transport.(*providerHttpTransport).contractAcquisition = self.multiClient
	client.Transport.(*providerHttpTransport).localWrite = self.multiClient
	client.Transport.(*providerHttpTransport).redirectPins = self.redirectPins
	// A URL request's HTTP/3 leg rides the same tun: a connected UDP socket
	// of its own stack, never one of the host's (http3.go).
	client.Transport.(*providerHttpTransport).dialPacket = self.tun.DialContext
	return client
}

// Tears the tunnel down. It is safe to call more than once; only the
// first call has effect and its result is what every call returns.
//
// The provider's flows end before Close returns. The derived client then
// keeps acknowledging the provider's late returns until it may be revoked
// (see tunnelTeardown): held by the pass's Retirements when it has room, so
// the caller is not held for that wait, and here otherwise. A held
// retirement's error is counted, not returned.
func (self *Tunnel) Close() error {
	self.closeOnce.Do(func() {
		// Read before lose below makes every tunnel look closed.
		path := self.retirementPath()
		// Stop watching first: the teardown below removes the provider from
		// the multi-client, which is not the path being lost. Anything still
		// holding Lost learns the tunnel is closed instead.
		self.unwatch()
		if self.unwatchSetup != nil {
			self.unwatchSetup()
		}
		self.lose(ErrTunnelClosed)
		teardown := &tunnelTeardown{
			path:          path,
			closeTimeout:  self.closeTimeout,
			retirements:   self.retirements,
			closeResolver: self.closeResolvers,
			drainReturns: func(ctx context.Context) {
				self.returns.wait(ctx, self.dataDone)
			},
			acknowledgeReturns: func() returnAcknowledgment {
				if !self.providerAdded.Load() || !self.packetSent.Load() {
					return returnAcknowledgment{outcome: retirementOutcomeUnused}
				}
				return self.returns.acknowledge(context.Background(), self.providerUp)
			},
			retireParts: func(ctx context.Context) error {
				self.unwatchAdded()
				return retireTunnelParts(
					ctx,
					self.cancelData,
					self.tun.Close,
					self.pumpDone,
					self.multiClient,
					self.generator,
					self.clientStrategy.Close,
					self.cancelLifecycle,
				)
			},
		}
		self.closeErr = teardown.close()
		self.setup.finish(self.closeErr)
	})
	return self.closeErr
}

// Retires the tun's DoH cache and the cache racing it, if any. Both dial
// through the tun, so both close before the drain (tunnelTeardown).
func (self *Tunnel) closeResolvers() {
	self.tun.DohCache().Close()
	if self.raceDohCache != nil {
		self.raceDohCache.Close()
	}
}

// How the tunnel came to be closed, for its retirement's metric: its
// provider left first (lost), its caller's context ended first (canceled),
// or its owner closed it with neither (closed).
func (self *Tunnel) retirementPath() string {
	if errors.Is(context.Cause(self.lost), ErrTunnelLost) {
		return retirementPathLost
	}
	select {
	case <-self.callerDone:
		return retirementPathCanceled
	default:
		return retirementPathClosed
	}
}

// Whether a provider is in the multi-client now, so a return could still
// reach the derived client.
func (self *Tunnel) providerUp() bool {
	for _, event := range self.multiClient.Monitor().ProviderEvents() {
		if event != nil && event.State.IsActive() {
			return true
		}
	}
	return false
}

// Sets added once a provider is active in the multi-client, and returns the
// unsubscribe. The monitor delivers callbacks with no lock held.
func watchProviderAdded(monitor connect.MultiClientMonitor, added *atomic.Bool) func() {
	record := func(events map[connect.Id]*connect.ProviderEvent) {
		for _, event := range events {
			if event != nil && event.State.IsActive() {
				added.Store(true)
				return
			}
		}
	}
	unsubscribe := monitor.AddMonitorEventCallback(func(_ *connect.WindowExpandEvent, events map[connect.Id]*connect.ProviderEvent, _ bool) {
		record(events)
	})
	// a provider added before the subscription
	record(monitor.ProviderEvents())
	return unsubscribe
}

// One tunnel's teardown as its steps, so their order and the hand-off to
// Retirements are testable without a provider.
//
// close ends the provider's flows while the whole data path is still live:
// closeResolver retires the tunnel's private DoH caches, whose pooled TLS
// connections would otherwise close only inside a netstack that can no longer
// send, and drainReturns holds teardown until the provider has gone quiet (see
// providerReturnDrain). retire then keeps the derived client acknowledging
// late returns (acknowledgeReturns) and only afterwards stops packet admission
// and revokes it (retireParts): a provider return that reached a revoked
// client would be retransmitted to it forever by an older provider sdk.
type tunnelTeardown struct {
	path               string
	closeTimeout       time.Duration
	retirements        *Retirements
	closeResolver      func()
	drainReturns       func(context.Context)
	acknowledgeReturns func() returnAcknowledgment
	retireParts        func(context.Context) error
}

// Ends the provider's flows within closeTimeout, then retires: held by
// retirements when it has room, which returns nil here, or in this call. A
// full owner holds the caller instead of growing.
func (self *tunnelTeardown) close() error {
	func() {
		ctx, cancel := context.WithTimeout(context.Background(), self.closeTimeout)
		defer cancel()
		self.closeResolver()
		self.drainReturns(ctx)
	}()
	held := self.retirements.hold(func() {
		if err := self.retire(); err != nil {
			tunnelRetirementErrorCounter.Inc()
		}
	})
	if held {
		return nil
	}
	if self.retirements != nil {
		tunnelRetirementBackpressureCounter.Inc()
	}
	return self.retire()
}

// Keeps the derived client acknowledging until it may be revoked, records
// the verdict, then makes every owner terminal within closeTimeout.
func (self *tunnelTeardown) retire() error {
	acknowledgment := self.acknowledgeReturns()
	recordTunnelRetirement(self.path, acknowledgment)
	ctx, cancel := context.WithTimeout(context.Background(), self.closeTimeout)
	defer cancel()
	return self.retireParts(ctx)
}

// Makes every layer's ownership terminal once the derived client may be
// revoked. The multi-client owns packet dispatch and windows, but generated
// transfer Clients and their OOB transports remain owned by
// ApiMultiClientGenerator; closing only the former leaves asynchronous
// retirement tails behind each short-lived probe.
//
// Every close is attempted even after an earlier one reports an error. This is
// teardown: an error is useful to the caller, but it is not permission to leak
// the remaining owners.
func retireTunnelParts(
	ctx context.Context,
	cancelData context.CancelFunc,
	closeTun func() error,
	pumpDone <-chan struct{},
	multiClient closeAndWaiter,
	generator closeAndWaiter,
	closeClientStrategy func(),
	cancelLifecycle context.CancelFunc,
) error {
	// Stop packet admission first. The lifecycle context deliberately remains
	// live through generator retirement so its final authenticated
	// remove-client request can complete.
	cancelData()
	errList := []error{wrapCloseError("tun", closeTun())}
	select {
	case <-pumpDone:
	case <-ctx.Done():
		errList = append(errList, fmt.Errorf("wait for tun packet pump: %w", ctx.Err()))
	}
	errList = append(errList,
		wrapCloseError("multi-client", multiClient.CloseAndWait(ctx)),
		wrapCloseError("generator", generator.CloseAndWait(ctx)),
	)
	closeClientStrategy()
	cancelLifecycle()
	if ctx.Err() != nil {
		// The grace deadline triggers cancellation, not ownership transfer.
		// Keep this probe's worker until stopped producers and their bounded
		// final credential requests are terminal; retain the original error.
		<-pumpDone
		errList = append(errList,
			wrapCloseError("multi-client final join", multiClient.CloseAndWait(context.Background())),
			wrapCloseError("generator final join", generator.CloseAndWait(context.Background())),
		)
	}
	return errors.Join(errList...)
}

// Names the owner a close error came from; nil stays nil.
func wrapCloseError(owner string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("close %s: %w", owner, err)
}

// The signature of net.Dialer.DialContext, which the tunnel's dialer has.
type dialContextFunc func(ctx context.Context, network string, address string) (net.Conn, error)

// Admits one TLS dial of host and returns the pins its handshake verifies
// against, and whether the dial belongs to a scoped URL-probe request. Both
// legs of a URL request admit through it: the HTTPS leg's DialTLSContext and
// the HTTP/3 leg's QUIC dial (http3.go).
//
// Allowlist-only: the set of hosts a probe dials is closed and known, so any
// host outside it is refused outright rather than allowed to connect at all.
// This is deliberately enforced here, not in checkPin/PinnedTlsConfig
// (pinning.go), because checkPin's "unpinned host passes" behavior is a
// documented, tested contract other callers may rely on for a general-purpose
// pinning verifier. This tunnel is the layer that actually knows the endpoint
// set is closed, so it is where "unknown host" can safely mean "reject"
// instead of "pass through". A URL request's redirect grant admits exactly
// its own target host, and is verified against the redirect pins.
func (self *providerHttpTransport) admitTls(ctx context.Context, host string) (map[string][]string, bool, error) {
	_, admitted := self.allowed[normalizeHost(host)]
	target, scoped := ctx.Value(providerUrlProbeKey{}).(providerUrlProbeTarget)
	if scoped {
		if target.host != normalizeHost(host) || self.resolver == nil {
			return nil, scoped, &providerHttpStageError{stage: "policy", err: errors.New("provider URL request lost its exact target or private resolver")}
		}
		admitted = admitted || target.redirect
	}
	if !admitted {
		return nil, scoped, &providerHttpStageError{stage: "policy", err: fmt.Errorf("%w: %s", ErrPinHostUnknown, host)}
	}
	tlsPins := self.pins
	if scoped && target.redirect && len(self.redirectPins) > 0 {
		tlsPins = self.redirectPins
	}
	return tlsPins, scoped, nil
}

// Builds an http.Client that dials exclusively through
// dial and applies certificate pinning per pins.
//
// pins is a map, not a prebuilt *tls.Config: PinnedTlsConfig
// returns a template whose VerifyPeerCertificate closure reads the
// template's own ServerName field, not a clone's. Cloning it per host and
// mutating ServerName on the clone would copy the func value but leave it
// bound to the original (empty) ServerName -- the check would then find no
// pin entry and silently pass, defeating pinning entirely while ordinary CA
// validation kept working. Building a fresh config per host with
// PinnedTlsConfigForHost(pins, host) avoids that trap by construction: the
// verifier closes over host by value, not over any *tls.Config field.
func httpClientOverDialer(dial dialContextFunc, pins map[string][]string, timeout time.Duration) *http.Client {
	return httpClientOverDialerWithHosts(dial, pins, nil, timeout)
}

// Like httpClientOverDialer, with an additional set
// of allowed-but-unpinned hosts. See Tunnel.HttpClientForHosts for why the
// egress-health destinations are allowed unpinned, and why that is not a
// weakening of pinning: pinned hosts are unaffected, an unpinned host still
// gets full WebPKI chain verification, and a host in neither set is still
// refused.
func httpClientOverDialerWithHosts(dial dialContextFunc, pins map[string][]string, extraHosts []string, timeout time.Duration) *http.Client {
	return httpClientOverDialerWithResolver(dial, nil, pins, extraHosts, timeout)
}

// Production supplies an owner-local resolution phase; synthetic/raw dialer
// callers retain their existing dial contract. Both retain identical TLS policy.
func httpClientOverDialerWithResolver(dial dialContextFunc, resolver *providerUrlResolver, pins map[string][]string, extraHosts []string, timeout time.Duration) *http.Client {
	// Normalized once, up front: this is the allowlist of the closed set of
	// hosts this tunnel is permitted to speak TLS to -- the pinned hosts plus
	// any explicitly-permitted unpinned hosts. Any https host not in this set
	// is refused below, in DialTLSContext -- see the ErrPinHostUnknown check.
	allowed := normalizePins(pins)
	for _, host := range extraHosts {
		host = normalizeHost(host)
		if host == "" {
			continue
		}
		if _, pinned := allowed[host]; pinned {
			// Already pinned: leave the pin set alone. An extra host must never
			// be able to remove a pin, or adding a name to the health table
			// would silently unpin a host the server chose to pin.
			continue
		}
		allowed[host] = nil
	}

	tr := &http.Transport{
		// The raw dialer is deliberately not installed as DialContext.
		// net/http uses DialContext for plain-http requests, which would
		// bypass both the allowlist and the pin check below -- they live in
		// DialTLSContext, and only https traffic reaches them. Refusing the
		// dial here kills the scheme before any bytes traverse the tunnel;
		// CheckRedirect (below) already refuses the downgrade-redirect route
		// to the same hole.
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return nil, &providerHttpStageError{stage: "policy", err: fmt.Errorf("%w (dial %s)", ErrPlainHttpRefused, addr)}
		},
		// TLSHandshakeTimeout is not set here: it only bounds the
		// transport's own internal TLS handshake, which never runs because
		// DialTLSContext (below) fully owns dialing and handshaking for
		// https requests. The timeout is instead applied explicitly to the
		// manual HandshakeContext call below, so the setting is real rather
		// than silently dead.
		//
		// IdleConnTimeout is not set here either: DisableKeepAlives is true,
		// so connections are never pooled or reused idle in the first
		// place -- there is nothing for an idle timeout to expire.
		DisableKeepAlives: true,

		// HTTP/2 is refused, explicitly rather than by accident.
		//
		// Standalone bandwidth diagnostics measure a provider by opening
		// bandwidth.StreamCount requests at once, because a single TCP flow
		// cannot exceed (connect's 1 MiB window / RTT) and N flows get N
		// windows. That only holds if N requests are N transport connections.
		// Multiplexed as N h2 streams over one connection they share one
		// window and the probe silently goes back to measuring 1 MiB / RTT --
		// with every test still green, because the requests are all still
		// made.
		//
		// Today h2 does not happen here for two separate incidental reasons:
		// this transport sets DialTLSContext, and http.Transport only attempts
		// h2 with a custom dialer when ForceAttemptHTTP2 is set; and
		// PinnedTlsConfigForHost offers no ALPN protocols, so no server can
		// select h2 anyway. Both are load-bearing for a measurement in another
		// package and neither says so where someone would change it. A
		// non-nil empty TLSNextProto is the direct statement, and it holds
		// regardless of what those two later become.
		TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
	probeTransport := &providerHttpTransport{Transport: tr, redirectPins: pins, allowed: allowed, pins: pins, resolver: resolver}
	tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		ctx, done, err := beginProviderHttpDial(ctx)
		if err != nil {
			return nil, &providerHttpStageError{stage: "dial_dns_or_socket", err: err}
		}
		defer done()
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			host = addr
		}

		tlsPins, scoped, err := probeTransport.admitTls(ctx, host)
		if err != nil {
			return nil, err
		}

		// The tunnel reports its own target DNS/TCP boundaries; its private DoH
		// HTTP transports cannot masquerade as the requested connection.
		trace := httptrace.ContextClientTrace(ctx)
		ctx, dialTrace := traceProviderHttpDial(ctx, network, addr)
		var raw net.Conn
		if resolver != nil {
			raw, err = resolver.dialContext(ctx, network, addr, dialTrace)
		} else {
			raw, err = dial(ctx, network, addr)
		}
		dialStage := dialTrace.finish(err)
		if err != nil {
			return nil, &providerHttpStageError{stage: dialStage, err: err}
		}

		handshakeCtx := ctx
		handshakeTimeout := timeout
		if scoped && (handshakeTimeout <= 0 || urlProbeTlsTimeout < handshakeTimeout) {
			handshakeTimeout = urlProbeTlsTimeout
		}
		if 0 < handshakeTimeout {
			var cancel context.CancelFunc
			handshakeCtx, cancel = context.WithTimeout(ctx, handshakeTimeout)
			defer cancel()
		}
		var readConn *providerUrlReadConn
		if scoped {
			deadline, _ := ctx.Deadline()
			readConn = &providerUrlReadConn{Conn: raw, ownerDeadline: deadline}
			raw = readConn
		}

		cfg := PinnedTlsConfigForHost(tlsPins, host)
		tlsConn := tls.Client(raw, cfg)
		if trace != nil && trace.TLSHandshakeStart != nil {
			trace.TLSHandshakeStart()
		}
		err = tlsConn.HandshakeContext(handshakeCtx)
		if trace != nil && trace.TLSHandshakeDone != nil {
			trace.TLSHandshakeDone(tlsConn.ConnectionState(), err)
		}
		if err != nil {
			raw.Close()
			return nil, &providerHttpStageError{stage: "tls", err: err}
		}
		if readConn != nil {
			readConn.idleTimeout = urlProbeReadIdleTimeout
		}
		return tlsConn, nil
	}
	return &http.Client{
		Transport: probeTransport,
		Timeout:   timeout,
		// A sampled destination that redirects declares the
		// redirect as its answer (egresshealth's ExpectStatus). Refusing
		// redirects closes off a provider MITM path where a host's response
		// 3xx's to a different host, or downgrades to plain http://, either
		// of which would be followed outside of the allowlist and any pin
		// check and could hand back a forged answer.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
