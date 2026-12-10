package dnshost

// server/cli/dns's two roles (DNS-M5-18; §12.6, §19.4, D-DNS-3, R-DNS-8, I-12):
// one binary, a thin host each.
//
//   - api: dnsservice.NewDnsApi over Store, on dns.bringyour.com, with certs'
//     challenge writer, the bearer digests and services.yml's lb inventory
//     from its secret_files (reading 6: services.yml is mounted, since
//     server.Vault has nothing to read under {vault: no}), each interface's
//     host from the same inventory, the router list from the same file's
//     stream services (DNS-M7-01), and every connect block's report kept in
//     Redis (edge_reports.go), from which each NS's served serial reads
//     (owner decision 808; QD-1458's sixth answer). It writes <root>'s own
//     records at start (DNS-M5-11). Ready on §12.14's tables, read by its
//     store probe.
//   - edge: dnsservice.NewDnsEdge, a FeedLoop over the block's HTTP feed and a
//     Prober of the lb interfaces, signing through the host's signer when
//     dns.yml names signer.socket (owner decision 809; signer.go), and else
//     with the ZSK its secret_files hold, against dns.yml's trust anchors. It
//     holds no Postgres or Redis handle at all, so I-12 holds by construction,
//     and with the core down it serves its local snapshot. Ready on a current
//     snapshot and a verified key set. Since owner decision 808 it runs in
//     connect's process (server/connect/dnsedge.go), taking UDP 53's queries
//     from WhoDis's decoder through its admission (DnsOtherHandler); RunHost's
//     edge role, serving UDP 53 beside the host's TCP listener, stays as the
//     in-process harness local runs and server/sidecare2e use.
//
// A role that cannot start for want of a file or a key is a not-ready engine,
// so its block serves /status, never answers queries, and a deploy reverts.
// RunHost runs either as a block, for server/cli/dns and for server/local's
// test dns edge, which hands the API its own key windows.
//
// Each secret file a role reads is a HostDeps field a test fills with its own,
// so a role run in a test reads none: the API's bearer digests, lb inventory,
// projection credential (as Projection) and DNSKEY windows (as KeyWindow), the
// edge's ZSK and bearer, and the svc- verifier the API's service-token routes
// verify under. What stays the process's when several hosts run in one test
// process (e2e-hosts-in-process): server's Postgres pools and Redis key-event
// subscriber; sidecar.yml, which server reads once per process
// (server.Testing_PushSidecarConfig); and model's record seams the API installs
// while it runs (SetDnsScopeLabelSource, SetApprovalGateStates,
// SetDnsRecordsAbuseGate), which api's own process installs too, so a test
// runs one dns API per process and stops it before the api it shares them with.
// HostDeps' listeners give a test's block ports the OS picked.

import (
	"context"
	"crypto"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
	"gopkg.in/yaml.v3"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/smtpedgeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/sidecarhost"
)

// The roles.
const (
	HostRoleApi  = "api"
	HostRoleEdge = "edge"
)

// What each role reads from its block's secret_files.
const (
	// The API block's bearer digests (plan-DNS-internal-route-credential).
	HostVerifyFileName = "internal-verify.yml"
	// vault's services.yml, for the lb inventory every feed answer names.
	HostServicesFileName = "services.yml"
	// An edge's current ZSK, in BIND's private key format (DNS-M5-04's LoadZsk): since owner decision 809 the
	// host's signer's alone, and an edge's only where it signs in its own process, as harnesses do.
	HostZskFileName = "dns-zsk.private"
	// The edge class's one bearer (§12.8; owner decision 810), which every connect block's dnsedge reads.
	HostCredentialFileName = "internal-dnsedge.yml"
)

// smtpedge.yml in config, whose sending addresses _spf.<root> lists and whose
// PTRs the edges' reverse zones answer (DNS-M9-02), read by both roles.
const HostSmtpEdgeFileName = "smtpedge.yml"

// The port an NS answers its SOA on.
const hostDnsPort = 53

// smtpedge.yml's sending addresses with their HELO names, as dnsservice takes
// them, read through smtpedgeservice's own loader so the two blocks read one
// schema: what DnsSettings.SetSendingAddresses sets beside dns.yml.
func LoadSendingAddresses(smtpedgeYaml []byte) ([]dnsservice.DnsSendingAddress, error) {
	smtpSettings, err := smtpedgeservice.LoadSmtpEdgeSettings(smtpedgeYaml)
	if err != nil {
		return nil, err
	}
	addresses := []dnsservice.DnsSendingAddress{}
	for _, sendingAddress := range smtpSettings.SendingAddresses {
		addresses = append(addresses, dnsservice.DnsSendingAddress{Address: sendingAddress.Address, Name: sendingAddress.HeloName})
	}
	return addresses, nil
}

// What a role is given.
type HostSettings struct {
	// dns.yml.
	Dns *dnsservice.DnsSettings
	// Where the block's secret_files mount: sidecarhost.ScopedVaultHome in a block.
	SecretDirectory string
	// edge: its bearer's file in SecretDirectory. Empty is the class's, HostCredentialFileName.
	CredentialFileName string
	// Core API projection origin for the API role, or DNS feed origin for the edge.
	ApiUrl string
	// edge: where each root's local snapshot lives, which must outlive the process.
	SnapshotDirectory string
	// edge: §19.10's start for a stopped NS, serving nothing until a reload.
	RequireReload bool
	// edge: the block's host and block as its reports name them (owner decision 810): its host's name in the lb
	// inventory, WARP_HOST matched to it, and WARP_BLOCK. Both or neither; with neither the prober knows no host
	// of its own and posts no report, as an edge did before the reports.
	Host  string
	Block string
	// sidecarhost.Run's: readiness's bounds and the status server's drain. nil: sidecarhost.DefaultRunSettings.
	Run *sidecarhost.RunSettings
}

// The seams a test replaces. nil takes the real one.
type HostDeps struct {
	// edge: the block's feed. nil is HTTP to ApiUrl over §6.9's service TLS (server.NewServiceHttpClient).
	Feed dnsservice.DnsFeed
	// edge: how probes reach the lb. nil dials TCP.
	ProbeDialer dnsservice.DnsProbeDialer
	// edge: where route probes go. nil posts to ApiUrl, over the feed's service TLS.
	RouteProbes dnsservice.DnsRouteProbeSink
	// api: the store. nil is Store over host.Redis. Only a Store has <root>'s records written at start,
	// since they go through model to Postgres, which a fake does not read.
	Store dnsservice.DnsStore
	// api: the projection carrier. nil reads through the dedicated core API credential.
	Projection sidecar.AclGateSource
	// api: optional SOA reader for a local authority.
	SoaReader dnsservice.DnsSoaReader
	// api: optional record authorization override. The hosted default uses the verified cache.
	RecordGate dnsservice.DnsRecordGate
	// api: optional TLSA receiver authorization override. The hosted default uses the same cache.
	KeyRecordGate dnsservice.DnsKeyRecordGate
	// api: each root's DNSKEY window released at now (§12.6's Keys). nil is DNS-M5-19's
	// KeyWindowRelease over the window files in secret_files (hostKeyWindowRelease); server/local's test
	// dns edge signs its own.
	KeyWindow func(root string, now time.Time) *dnsservice.DnsKeyWindow
	// api: the internal routes' bearer digests. nil reads HostVerifyFileName from the secret directory,
	// and a block with no file has none, so every internal route refuses.
	Auth dnsservice.DnsInternalAuth
	// api: the lb inventory every feed answer names. nil reads HostServicesFileName from the secret
	// directory, and a block with no file names none.
	Interfaces []dnsservice.DnsLbInterface
	// edge: the ZSK the edge signs with in its own process, and the signer's: the key it serves. nil: the edge
	// signs through the host's signer when dns.yml names signer.socket, and else reads HostZskFileName from the
	// secret directory, as the signer always does.
	Zsk crypto.Signer
	// edge: what signs in place of the ZSK, ahead of Zsk and the host's signer: a test's.
	ZskSigner dnsservice.DnsZskSigner
	// signer: the socket it serves, already bound, which it takes. nil takes dns.yml's signer.socket over.
	SignerListener net.Listener
	// api: where every connect block's report is kept (owner decisions 808, 810). nil is EdgeReports over the
	// store's Redis where the store is a Store, and none for another store.
	EdgeReports dnsservice.DnsEdgeReportStore
	// edge: the bearer its feed and route probes send. nil reads the credential file from the secret
	// directory; unread when Feed and RouteProbes are both given.
	Bearer string
	// The svc- key set's public verifier, which the API's service-token routes verify callers' tokens
	// under: vault's oauth-jwks-svc.json, read once by the process (oauth.VerifyServiceToken). RunHost's
	// alone, as the ServiceHost it builds.
	ServiceTokens *oauth.ServiceTokenVerifier
	// Listeners already bound, which RunHost serves in place of binding HostPorts', and takes: a test's
	// on 127.0.0.1:0, so the OS picks each port. StatusListener serves /status, and the API's routes;
	// DnsListener and DnsPacketConn the edge's TCP and UDP DNS. nil binds the port as warp maps it.
	StatusListener net.Listener
	DnsListener    net.Listener
	DnsPacketConn  net.PacketConn
}

// The ports a role's block serves on, as warp maps them to the host's (WARP_PORTS).
type HostPorts struct {
	// GET /status's, which also serves the API's routes: 80 in a block.
	Status int
	// edge: DNS over UDP and TCP: 53 in a block.
	Dns int
}

// A role that could not start: never ready, and why in its log.
type notReadyEngine struct{}

func (notReadyEngine) Ready() bool { return false }
func (notReadyEngine) Drain()      {}
func (notReadyEngine) Close()      {}

// Reads name from the secret directory, or os.ErrNotExist.
func readHostSecret(settings *HostSettings, name string) ([]byte, error) {
	if name == "" || strings.ContainsAny(name, "/\\") {
		return nil, fmt.Errorf("dns host: secret file %q", name)
	}
	return os.ReadFile(filepath.Join(settings.SecretDirectory, name))
}

// The warp service W4 sends a router interface's TCP 25 to: mxedge's router
// (§19.5), as against mxedge-platform on rpt.bringyour.com's two interfaces.
const hostRouterService = "mxedge"

// What the router list reads of services.yml's active lb version: the
// version's stream services, and each interface's own, which override the
// version's port by port (warp's SetDefaultStreamPortServices).
type hostStreamServicesYaml struct {
	Domain   string `yaml:"domain"`
	Versions []struct {
		Lb struct {
			TcpStreamPortServices map[int]string `yaml:"tcp_stream_port_services"`
			Interfaces            map[string]map[string]struct {
				TcpStreamPortServices map[int]string `yaml:"tcp_stream_port_services"`
			} `yaml:"interfaces"`
		} `yaml:"lb"`
	} `yaml:"versions"`
}

// An lb interface's name as the feed, sidecar.yml's drained list, the
// `<env>-lb` sets and lbmap name it (TLS-M5-03, TLS-M6-01): `<host>-<iface>`,
// the host the inventory's short one with its dots made hyphens.
func hostLbInterfaceName(host string, interfaceName string) string {
	return strings.ReplaceAll(host, ".", "-") + "-" + interfaceName
}

// The lb inventory's interfaces as a feed answer names them: every edge host's
// public interfaces, named by hostLbInterfaceName, each with its host's inventory
// name (owner decision 810), each a router (DNS-M7-01) when W4
// sends its TCP routerPort to mxedge's router, by its own
// tcp_stream_port_services or else its version's (§19.5). Until W4's M7 half
// names mxedge no interface is a router, and mx answers no address: the closed
// direction.
func hostLbInterfaces(servicesYaml []byte, routerPort int) ([]dnsservice.DnsLbInterface, error) {
	inventory, err := server.ParseServicesLbInventory(servicesYaml)
	if err != nil {
		return nil, err
	}
	var streamServices hostStreamServicesYaml
	if err := yaml.Unmarshal(servicesYaml, &streamServices); err != nil {
		return nil, fmt.Errorf("services.yml: %w", err)
	}
	if len(streamServices.Versions) == 0 {
		return nil, errors.New("services.yml: no active version")
	}
	active := &streamServices.Versions[0].Lb
	routerNames := map[string]bool{}
	for configuredHost, configuredInterfaces := range active.Interfaces {
		host := server.ServicesLbHostName(streamServices.Domain, configuredHost)
		for interfaceName, configured := range configuredInterfaces {
			service, ok := configured.TcpStreamPortServices[routerPort]
			if !ok {
				service = active.TcpStreamPortServices[routerPort]
			}
			routerNames[host+"/"+interfaceName] = service == hostRouterService
		}
	}
	interfaces := []dnsservice.DnsLbInterface{}
	for host, hostInterfaces := range inventory.Interfaces {
		for _, lbInterface := range hostInterfaces {
			// the host by its inventory name, which each edge block's report names its own by (owner decision 810)
			entry := dnsservice.DnsLbInterface{Name: hostLbInterfaceName(host, lbInterface.Interface), Host: host}
			entry.Router = routerNames[host+"/"+lbInterface.Interface]
			if lbInterface.Ipv4 != "" {
				if entry.Ipv4, err = netip.ParseAddr(lbInterface.Ipv4); err != nil {
					return nil, err
				}
			}
			if lbInterface.Ipv6 != "" {
				if entry.Ipv6, err = netip.ParseAddr(lbInterface.Ipv6); err != nil {
					return nil, err
				}
			}
			interfaces = append(interfaces, entry)
		}
	}
	return interfaces, nil
}

// Each NS's SOA address: its glue in each root's root_records, on port 53.
func hostNsAddresses(settings *dnsservice.DnsSettings) map[string][]netip.AddrPort {
	addresses := map[string][]netip.AddrPort{}
	for _, records := range settings.RootRecords {
		for ns, glue := range records.Glue {
			for _, text := range glue {
				if address, err := netip.ParseAddr(text); err == nil {
					addresses[ns] = append(addresses[ns], netip.AddrPortFrom(address, hostDnsPort))
				}
			}
		}
	}
	return addresses
}

// The API role's DNSKEY windows (DNS-M5-19): each root's window file from
// secret_files (dnsservice.DnsKeyWindowFileName), verified by dns.yml's anchors.
// A root with no file has no window, so no edge it feeds becomes ready; a file
// that does not read or verify refuses the block, so a deploy reverts rather
// than serve a window no edge accepts.
func hostKeyWindowRelease(settings *HostSettings, host *sidecar.ServiceHost) (*dnsservice.KeyWindowRelease, error) {
	files := []*dnsservice.DnsKeyWindowFile{}
	for _, root := range settings.Dns.Roots {
		data, err := readHostSecret(settings, dnsservice.DnsKeyWindowFileName(root))
		if errors.Is(err, os.ErrNotExist) {
			glog.Warningf("[dns]no DNSKEY windows for %s: its edges serve nothing until a ceremony's file is mounted\n", root)
			continue
		}
		if err != nil {
			return nil, err
		}
		file, err := dnsservice.ParseDnsKeyWindowFile(data)
		if err != nil {
			return nil, fmt.Errorf("dns api: %s: %w", dnsservice.DnsKeyWindowFileName(root), err)
		}
		if file.Root != root {
			return nil, fmt.Errorf("dns api: %s holds %s's windows", dnsservice.DnsKeyWindowFileName(root), file.Root)
		}
		files = append(files, file)
	}
	metrics := host.Metrics
	if metrics == nil {
		return nil, errors.New("dns api: no metrics")
	}
	return dnsservice.NewKeyWindowRelease(settings.Dns, files, metrics, nil)
}

// Where the API keeps every connect block's report (owner decisions 808, 810):
// deps.EdgeReports, else EdgeReports on the Redis of a Store, the {dns}edges
// family §2.8's dns-1 row names (QD-1474). Another store has none, and the API
// then keeps no report, names no failed mark and answers GET edges 503.
func hostApiEdgeReports(store dnsservice.DnsStore, deps *HostDeps) (dnsservice.DnsEdgeReportStore, error) {
	if deps.EdgeReports != nil {
		return deps.EdgeReports, nil
	}
	pgStore, ok := store.(*Store)
	if !ok {
		return nil, nil
	}
	redis, ok := pgStore.redis.(EdgeReportsRedis)
	if !ok {
		return nil, nil
	}
	return NewEdgeReports(redis)
}

// How the API reads each NS's served serial: deps.SoaReader where a test or a
// local authority gives one; else every block's behind the NS, from their
// reports (QD-1458's sixth answer), since an interface splits its sources
// across connect's blocks; else, with no report store, each NS's SOA over TCP
// at its glue, as before the reports.
func hostApiSoaReader(settings *dnsservice.DnsSettings, deps *HostDeps, edgeReports dnsservice.DnsEdgeReportStore, clock sidecar.Clock) dnsservice.DnsSoaReader {
	switch {
	case deps.SoaReader != nil:
		return deps.SoaReader
	case edgeReports != nil:
		return dnsservice.NewDnsReportedSoaReader(edgeReports, settings, clock)
	}
	return dnsservice.NewDnsTcpSoaReader(hostNsAddresses(settings))
}

// The API role (see the file header). Returns the block, or a not-ready engine
// and why when it cannot start.
func NewApiHost(ctx context.Context, host *sidecar.ServiceHost, settings *HostSettings, deps *HostDeps) (engine sidecar.Engine, returnErr error) {
	if deps == nil {
		deps = &HostDeps{}
	}
	cleanup := []func(){}
	stop := sync.OnceFunc(func() {
		for i := len(cleanup) - 1; i >= 0; i-- {
			cleanup[i]()
		}
	})
	defer func() {
		if returnErr != nil {
			stop()
		}
	}()
	store := deps.Store
	if store == nil {
		if host.Redis == nil {
			return notReadyEngine{}, errors.New("dns api: no redis")
		}
		pgStore, err := NewStore(host.Redis)
		if err != nil {
			return notReadyEngine{}, err
		}
		store = pgStore
		cleanup = append(cleanup, pgStore.Close)
	}
	canaries := NewCanaries()
	edgeReports, err := hostApiEdgeReports(store, deps)
	if err != nil {
		return notReadyEngine{}, err
	}
	apiDeps := &dnsservice.DnsApiDeps{
		// every connect block's report (owner decisions 808, 810): the feed's failed marks, GET edges, and
		// each NS's served serial
		EdgeReports:    edgeReports,
		SoaReader:      hostApiSoaReader(settings.Dns, deps, edgeReports, host.ClockOrReal()),
		Challenges:     NewChallenges(),
		Canaries:       canaries,
		ReadyStore:     canaries,
		CanaryVerdicts: canaries,
		// certs' CAA canaries for a strong-mode custom host's probe (DNS-M6-05)
		CaaCanaries: NewCaaCanaries(),
		// the custom-host map for lbmap and the edges' route probes (DNS-M6-03)
		CustomHostMaps: NewCustomHostMaps(),
		KeyWindow:      deps.KeyWindow,
		Records:        NewRecords(),
		Reclaims:       NewReclaims(),
		KeyRecords:     NewKeyRecords(),
		KeyRecordGate:  deps.KeyRecordGate,
		RecordGate:     deps.RecordGate,
	}
	if apiDeps.KeyWindow == nil {
		release, err := hostKeyWindowRelease(settings, host)
		if err != nil {
			return notReadyEngine{}, err
		}
		apiDeps.KeyWindow = release.Window
	}
	if deps.Auth != nil {
		apiDeps.Auth = deps.Auth
	} else if verifyYaml, err := readHostSecret(settings, HostVerifyFileName); err == nil {
		auth, err := dnsservice.NewDnsInternalVerifier(verifyYaml)
		if err != nil {
			return notReadyEngine{}, err
		}
		apiDeps.Auth = auth
	} else if !errors.Is(err, os.ErrNotExist) {
		return notReadyEngine{}, err
	}
	if deps.Interfaces != nil {
		interfaces := append([]dnsservice.DnsLbInterface{}, deps.Interfaces...)
		apiDeps.Interfaces = func() []dnsservice.DnsLbInterface {
			return interfaces
		}
	} else if servicesYaml, err := readHostSecret(settings, HostServicesFileName); err == nil {
		interfaces, err := hostLbInterfaces(servicesYaml, settings.Dns.Probe.SmtpPort)
		if err != nil {
			return notReadyEngine{}, err
		}
		apiDeps.Interfaces = func() []dnsservice.DnsLbInterface {
			return interfaces
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return notReadyEngine{}, err
	}
	if _, postgres := store.(*Store); postgres {
		apiDeps.ProbeReadiness = canaries.ProbeReadiness
	}
	if apiDeps.RecordGate == nil || apiDeps.KeyRecordGate == nil {
		stop, err := installDnsProjection(ctx, host, settings, deps.Projection, nil, apiDeps)
		if err != nil {
			return notReadyEngine{}, err
		}
		cleanup = append(cleanup, stop)
	}
	if host.Abuse != nil {
		cleanup = append(cleanup, model.SetDnsRecordsAbuseGate(host.Abuse))
	}
	api, err := dnsservice.NewDnsApi(ctx, host, settings.Dns, store, apiDeps)
	if err != nil {
		return notReadyEngine{}, err
	}
	// <root>'s own records, which wait for the next start if they cannot be
	// written now (a restore, or no tables)
	if _, postgres := store.(*Store); postgres && server.SidecarMg5Linked() {
		if err := model.DnsReconcileRootRecords(ctx, settings.Dns); err != nil {
			glog.Warningf("[dns]root records wait for the next start: %v\n", err)
		}
	}
	return &apiHost{DnsApi: api, stop: stop}, nil
}

// Release the process's projection watcher and model views after draining the API.
type apiHost struct {
	*dnsservice.DnsApi
	stop func()
}

func (self *apiHost) Close() {
	self.DnsApi.Close()
	self.stop()
}

// The edge role: an edge, its feed loop, its prober, the admission connect's WhoDis decoder hands UDP 53's
// queries to, and its client of the host's signer when it signs through one, as one engine.
type EdgeHost struct {
	edge      *dnsservice.DnsEdge
	loop      *dnsservice.FeedLoop
	prober    *dnsservice.Prober
	admission *dnsservice.DnsEdgeAdmission
	// nil where the edge signs in its own process
	signerClient *dnsservice.DnsSignerClient
}

var _ sidecar.StreamEngine = (*EdgeHost)(nil)

// The edge role (see the file header). Returns the engine, or a not-ready one
// and why when a file, a key or an anchor is missing or refused. host's Redis
// is never read. What signs is deps.ZskSigner or deps.Zsk where a test gives
// one, else the host's signer through a DnsSignerClient when dns.yml names
// signer.socket (owner decision 809), else the ZSK file in secret_files.
func NewEdgeHost(ctx context.Context, host *sidecar.ServiceHost, settings *HostSettings, deps *HostDeps) (sidecar.StreamEngine, error) {
	if deps == nil {
		deps = &HostDeps{}
	}
	// what started here stops when a later part fails
	cleanup := []func(){}
	refuse := func(err error) (sidecar.StreamEngine, error) {
		for i := len(cleanup) - 1; i >= 0; i-- {
			cleanup[i]()
		}
		return notReadyStreamEngine{}, err
	}
	zsk := deps.Zsk
	zskSigner := deps.ZskSigner
	var signerClient *dnsservice.DnsSignerClient
	switch {
	case zskSigner != nil || zsk != nil:
	case settings.Dns.Signer.Socket != "":
		// the host's signer holds the key, apart from this process (owner decision 809)
		client, err := dnsservice.NewDnsSignerClient(ctx, host, settings.Dns, nil)
		if err != nil {
			return refuse(fmt.Errorf("dnsedge: signer: %w", err))
		}
		cleanup = append(cleanup, client.Close)
		signerClient = client
		zskSigner = client
	default:
		zskData, err := readHostSecret(settings, HostZskFileName)
		if err != nil {
			return refuse(fmt.Errorf("dnsedge: zsk: %w", err))
		}
		if zsk, err = dnsservice.LoadZsk(zskData); err != nil {
			return refuse(fmt.Errorf("dnsedge: zsk: %w", err))
		}
	}
	anchors := map[string][]*dns.DNSKEY{}
	for _, root := range settings.Dns.Roots {
		rootAnchors, err := dnsservice.ParseDnsTrustAnchors(root, settings.Dns.TrustAnchors[root])
		if err != nil {
			return refuse(fmt.Errorf("dnsedge: %s's trust anchors: %w", root, err))
		}
		anchors[root] = rootAnchors
	}
	feed := deps.Feed
	routeProbes := deps.RouteProbes
	if feed == nil || routeProbes == nil {
		bearer := deps.Bearer
		if bearer == "" {
			credentialFileName := settings.CredentialFileName
			if credentialFileName == "" {
				credentialFileName = HostCredentialFileName
			}
			credentialData, err := readHostSecret(settings, credentialFileName)
			if err != nil {
				return refuse(fmt.Errorf("dnsedge: credential: %w", err))
			}
			if bearer, err = dnsservice.LoadDnsInternalCredential(credentialData); err != nil {
				return refuse(err)
			}
		}
		// the dns API is one of URnetwork's services, so the edge's feed and route probes hold §6.9's service TLS
		// toward it (D-PROTO-29, sig-kem-edges): TLS 1.3, X25519MLKEM768 alone and an RSA or P-384 chain, an API or
		// a middlebox without them sent nothing, while the edge serves its local snapshot
		client := server.NewServiceHttpClient()
		var err error
		if feed == nil {
			if feed, err = dnsservice.NewDnsFeedHttp(settings.ApiUrl, bearer, client, settings.Dns); err != nil {
				return refuse(err)
			}
		}
		if routeProbes == nil {
			if routeProbes, err = dnsservice.NewDnsRouteProbeSinkHttp(settings.ApiUrl, bearer, client, settings.Dns); err != nil {
				return refuse(err)
			}
		}
	}
	dialer := deps.ProbeDialer
	if dialer == nil {
		dialer = dnsservice.NewDnsNetProbeDialer()
	}
	edge, err := dnsservice.NewDnsEdge(ctx, host, settings.Dns, nil)
	if err != nil {
		return refuse(err)
	}
	cleanup = append(cleanup, edge.Close)
	proberDeps := &dnsservice.ProberDeps{
		Dialer:      dialer,
		RouteProbes: routeProbes,
		Host:        settings.Host,
		Block:       settings.Block,
	}
	if settings.Host != "" || settings.Block != "" {
		proberDeps.Status = dnsservice.NewDnsEdgeStatus(edge, zskSigner)
	}
	prober, err := dnsservice.NewProber(ctx, host, settings.Dns, proberDeps, edge.SetHealthySet)
	if err != nil {
		return refuse(err)
	}
	cleanup = append(cleanup, prober.Close)
	admission, err := dnsservice.NewDnsEdgeAdmission(ctx, edge, nil)
	if err != nil {
		return refuse(err)
	}
	cleanup = append(cleanup, admission.Close)
	loopDeps := &dnsservice.FeedLoopDeps{
		Feed:              feed,
		Edge:              edge,
		Anchors:           anchors,
		SnapshotDirectory: settings.SnapshotDirectory,
		RequireReload:     settings.RequireReload,
		OnInterfaces:      prober.SetInterfaces,
	}
	if zskSigner != nil {
		loopDeps.ZskSigner = zskSigner
	} else {
		loopDeps.Zsk = zsk
	}
	loop, err := dnsservice.NewFeedLoop(ctx, host, settings.Dns, loopDeps)
	if err != nil {
		return refuse(err)
	}
	return &EdgeHost{edge: edge, loop: loop, prober: prober, admission: admission, signerClient: signerClient}, nil
}

// Whether the edge serves every root from a checked view.
func (self *EdgeHost) Ready() bool {
	return self.edge.Ready()
}

// The serial root is served at, zero before any view, and a channel that closes when it changes, so a
// caller waits for a serial with no sleep.
func (self *EdgeHost) ServedSerial(root string) (uint64, chan struct{}) {
	return self.edge.ServedSerial(root)
}

// Stops new TCP work and lets queries in flight finish.
func (self *EdgeHost) Drain() {
	self.edge.Drain()
}

// Stops answering the decoder's queries first, then the feed, which writes the
// local snapshot and lets its directory go, then the prober, the edge, which
// closes every socket, and the client of the host's signer.
func (self *EdgeHost) Close() {
	self.admission.Close()
	self.loop.Close()
	self.prober.Close()
	self.edge.Close()
	if self.signerClient != nil {
		self.signerClient.Close()
	}
}

// TCP 53, which the host binds.
func (self *EdgeHost) Serve(listener net.Listener) error {
	return self.edge.Serve(listener)
}

// UDP 53, bound by the role's main beside the host's TCP listener. Returns
// when the edge or conn closes.
func (self *EdgeHost) ServeUdp(conn net.PacketConn) error {
	return self.edge.ServePacket(conn)
}

// The DnsOtherHandler connect's WhoDis decoder takes for conn, the socket it
// reads UDP 53 from (owner decision 808): each query it hands over is admitted
// to the edge's bounded workers without waiting, or dropped and counted, and
// answered to its source on conn.
func (self *EdgeHost) DnsOtherHandler(conn net.PacketConn) func(query []byte, addr net.Addr) {
	return self.admission.Handler(conn)
}

// A stream role that could not start: never ready, and serving nothing.
type notReadyStreamEngine struct {
	notReadyEngine
}

func (notReadyStreamEngine) Serve(listener net.Listener) error {
	return listener.Close()
}

// The engine for role, api or edge: NewApiHost's or NewEdgeHost's, or a
// not-ready one and why for a role that is neither or cannot start.
func NewHost(ctx context.Context, role string, host *sidecar.ServiceHost, settings *HostSettings, deps *HostDeps) (sidecar.Engine, error) {
	switch role {
	case HostRoleApi:
		return NewApiHost(ctx, host, settings, deps)
	case HostRoleEdge:
		return NewEdgeHost(ctx, host, settings, deps)
	}
	return notReadyEngine{}, fmt.Errorf("dns host: role %q is neither %s nor %s", role, HostRoleApi, HostRoleEdge)
}

// Runs role as a block until ctx ends, through sidecarhost.Run (§19.4): the
// API on a host with Postgres, ready once MG2's and MG5's tables read, or the
// edge on a host with no Redis or Postgres handle at all (I-12), its UDP port
// bound beside the host's TCP listener. A role that cannot start logs why and
// serves /status not ready. Returns early only for a role that is neither, or
// options no block could run.
func RunHost(ctx context.Context, role string, settings *HostSettings, deps *HostDeps, ports *HostPorts) error {
	if deps == nil {
		deps = &HostDeps{}
	}
	if ports == nil {
		ports = &HostPorts{}
	}
	var runSettings *sidecarhost.RunSettings
	if settings != nil {
		runSettings = settings.Run
	}
	switch role {
	case HostRoleApi:
		host := sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{
			Postgres: true,
			// §21.7's standing and network_verified in memory, loaded from
			// this host's Postgres off the record writes' path (ABUSE-M5-07)
			Abuse:         model.NewAbuseGate(ctx, nil, nil),
			ServiceTokens: deps.ServiceTokens,
		})
		engine, err := NewApiHost(ctx, host, settings, deps)
		if err != nil {
			glog.Errorf("[dns]the api role is not ready: %v\n", err)
		}
		options := &sidecarhost.RunOptions{
			Service:        "dns",
			StatusPort:     ports.Status,
			StatusListener: deps.StatusListener,
			Settings:       runSettings,
			Engine:         engine,
			Postgres:       true,
			Groups: []*sidecarhost.RunGroup{
				{Name: "MG2", Linked: server.SidecarMg2Linked},
				{Name: "MG5", Linked: server.SidecarMg5Linked},
			},
		}
		if httpEngine, ok := engine.(sidecar.HttpEngine); ok {
			options.Http = httpEngine
		}
		return sidecarhost.Run(ctx, options)
	case HostRoleEdge:
		host := sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{ServiceTokens: deps.ServiceTokens})
		// an edge holds no Redis or Postgres handle at all (I-12)
		host.Redis = nil
		engine, err := NewEdgeHost(ctx, host, settings, deps)
		if err != nil {
			glog.Errorf("[dns]the edge role is not ready: %v\n", err)
		}
		dnsPort := ports.Dns
		if deps.DnsListener != nil && dnsPort == 0 {
			// the block's port as the listener names it, which is warp's DNS port in a block
			dnsPort = hostDnsPort
		}
		options := &sidecarhost.RunOptions{
			Service: "dnsedge", StatusPort: ports.Status, StatusListener: deps.StatusListener, Settings: runSettings,
			Engine: engine, Stream: engine,
			Listeners: []*sidecarhost.RunListener{{Port: dnsPort, Listener: deps.DnsListener}},
		}
		if edgeHost, ok := engine.(*EdgeHost); ok && deps.DnsListener != nil {
			options.StatusHeaders = edgeHost.RolloutStatusHeaders
			// a test's bound sockets: UDP served beside the TCP listener it gave, as a block's are
			conns := []net.PacketConn{}
			if deps.DnsPacketConn != nil {
				conns = append(conns, deps.DnsPacketConn)
			}
			return runWithHostConns(ctx, options, conns, edgeHost.ServeUdp, sidecarhost.Run)
		}
		if deps.DnsPacketConn != nil {
			deps.DnsPacketConn.Close()
		}
		if edgeHost, ok := engine.(*EdgeHost); ok {
			options.StatusHeaders = edgeHost.RolloutStatusHeaders
			ipv4, ipv6, hostPort := server.RequireListenIpPort(ports.Dns)
			var addresses []netip.AddrPort
			for _, ip := range []string{ipv4, ipv6} {
				if ip == "" {
					continue
				}
				address, err := netip.ParseAddrPort(net.JoinHostPort(ip, strconv.Itoa(hostPort)))
				if err != nil {
					edgeHost.Close()
					return errors.New("invalid allocated DNS listener")
				}
				addresses = append(addresses, address)
			}
			if ipv6 != "" {
				options.Listeners[0].Addresses = addresses
			}
			return runWithHostUdp(ctx, options, addresses, edgeHost.ServeUdp, sidecarhost.Run)
		}
		return sidecarhost.Run(ctx, options)
	}
	return fmt.Errorf("dns host: role %q is neither %s nor %s", role, HostRoleApi, HostRoleEdge)
}

// Bind before the shared host can signal ready. Losing the packet listener ends the block and
// withdraws its TCP and status listeners as well.
func runWithHostUdp(ctx context.Context, options *sidecarhost.RunOptions, addresses []netip.AddrPort, serve func(net.PacketConn) error, run func(context.Context, *sidecarhost.RunOptions) error) error {
	var listenConfig net.ListenConfig
	var conns []net.PacketConn
	closeConns := func() {
		for _, conn := range conns {
			conn.Close()
		}
	}
	for _, address := range addresses {
		network := "udp"
		if address.Addr().Is6() {
			network = "udp6"
		} else if len(addresses) > 1 {
			network = "udp4"
		}
		conn, err := listenConfig.ListenPacket(ctx, network, address.String())
		if err != nil {
			closeConns()
			glog.Errorf("[dns]UDP listener unavailable: %v\n", hostErrorWithoutAddress(err))
			options.Engine.Close()
			options.Stream = notReadyStreamEngine{}
			options.Engine = options.Stream
			options.StatusHeaders = nil
			return run(ctx, options)
		}
		conns = append(conns, conn)
	}
	return runWithHostConns(ctx, options, conns, serve, run)
}

// runWithHostUdp's serve and run over conns already bound, which it takes and closes.
func runWithHostConns(ctx context.Context, options *sidecarhost.RunOptions, conns []net.PacketConn, serve func(net.PacketConn) error, run func(context.Context, *sidecarhost.RunOptions) error) error {
	closeConns := func() {
		for _, conn := range conns {
			conn.Close()
		}
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	var done sync.WaitGroup
	for _, conn := range conns {
		done.Go(func() {
			err := serve(conn)
			if err == nil {
				err = errors.New("UDP listener stopped")
			}
			cancel(fmt.Errorf("dns UDP listener ended: %w", hostErrorWithoutAddress(err)))
		})
	}
	err := run(runCtx, options)
	cancel(context.Canceled)
	closeConns()
	done.Wait()
	if ctx.Err() == nil && !errors.Is(context.Cause(runCtx), context.Canceled) {
		return context.Cause(runCtx)
	}
	return err
}

// The port alone names a socket in the log, which carries no address (I-13), and a net.OpError prints
// the addresses it failed on.
func hostErrorWithoutAddress(err error) error {
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Err != nil {
		return opErr.Err
	}
	return err
}
