package connect

// dnsedge in connect's process (§12.6's dnsedge block and Placement, D-DNS-3, R-DNS-8; owner decisions 808 to 810;
// QD-1458). The zone's edge role runs in every connect block on every edge: WhoDis's decode53 translation on UDP 53
// keeps each TXT question under a WhoDis tld and hands every other well-formed query to dnsedge's admission
// (ConnectHandlerSettings.DnsOtherHandler), whose bounded workers answer a served root's names and REFUSE the rest,
// so WhoDis keeps 53 on every interface and any edge address can be an NS by a glue change alone.
//
// It is off unless sidecar.yml's dnsedge switch reads on as connect starts (QD-1458's eighth answer); off, nothing
// of it runs and the decoder's handler stays nil, as before owner decision 808. On, it starts only when all of
// these hold, and otherwise refuses connect's start, so a deploy reverts rather than serve an edge address without
// the zone, as §12.6 says of the front's start for a root/tld overlap:
//
//   - dns.yml loads (dnshost.LoadHostDnsSettings);
//   - it names signer.socket, since connect's process, which parses untrusted transport traffic, never holds the
//     ZSK: the host's signer does (owner decision 809);
//   - no served root sits under or over one of WhoDis's tlds, which would send the zone's queries to WhoDis or
//     WhoDis's to the zone;
//   - WARP_DATA is present: each block keeps its local snapshot in connect's data volume, which survives a
//     redeploy, at $WARP_DATA/dnsedge/<WARP_BLOCK>, one directory a block, locked to one writer while a
//     redeploy runs the block's successor beside it (QD-1458's ninth answer);
//   - UR_DNS_URL names the dns API block it feeds from (QD-1458's thirteenth answer), and the class's one bearer,
//     internal-dnsedge.yml, reads from connect's vault (owner decision 810).
//
// On a block whose connect fronts its lb interfaces (connect-alt, front*.go), the front hands dnsedge the same
// queries from each public whodis group's decoder, and TCP 53's connections, the role's alone, from its dns
// sockets (§19.5's W9; front_dns.go); the front refuses its start for a root over or under one of its route
// table's whodis tlds, as this does for the trusted listener's.
//
// It builds a ServiceHost of its own with no Redis and no Postgres handle (I-12), and dnshost's edge host on it,
// which signs through the host's signer, so with the core down it keeps serving and signing from its view. Its
// reports name its host as the lb inventory does, WARP_HOST matched to the vault's services.yml as the mover's
// inventory matches it, and its block as WARP_BLOCK names it (owner decision 810). Connect's readiness never waits
// on it: it answers no zone query before its first self-checked view (§12.6). A panic in it ends its query alone
// (dnsservice.DnsEdgeAdmission).

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"

	"github.com/miekg/dns"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/dnshost"
	"github.com/urnetwork/server/sidecarhost"
)

// The directory under WARP_DATA that holds every block's snapshot directory.
const connectDnsEdgeDataDirectoryName = "dnsedge"

// What dnsedge in connect's process is built from: the process's environment and config, or a test's.
type connectDnsEdgeOptions struct {
	// sidecar.yml's dnsedge switch as connect started. Off builds nothing.
	enabled bool
	// dns.yml, or why it does not load.
	dns    *dnsservice.DnsSettings
	dnsErr error
	// WhoDis's tlds on UDP 53, as the decoder matches them (ConnectHandlerSettings.ListenDnsTlds).
	whoDisTlds []string
	// WARP_DATA, the data volume's mount.
	dataDirectory string
	// The dns API block's base URL, UR_DNS_URL.
	apiUrl string
	// The class's bearer from internal-dnsedge.yml, or why it does not read.
	bearer    string
	bearerErr error
	// The block's host as the lb inventory names it and its block: both or neither.
	host  string
	block string
	// The edge host's seams, a test's. nil takes every real one.
	deps *dnshost.HostDeps
	// The block's ServiceHost, a test's. nil builds one with no Redis or Postgres handle.
	serviceHost *sidecar.ServiceHost
}

// dnsedge as a running connect block holds it: the edge host, whose admission the decoder hands queries to.
type connectDnsEdge struct {
	edgeHost *dnshost.EdgeHost
	host     *sidecar.ServiceHost
	// dns.yml's roots, which the lb_alt front checks against its whodis tlds at its start (front_dns.go)
	roots []string
}

// Refuses a served root that sits under or over one of WhoDis's tlds, a tld equal to a root included.
func checkConnectDnsEdgeRoots(roots []string, whoDisTlds []string) error {
	for _, root := range roots {
		for _, tld := range whoDisTlds {
			tld = dns.CanonicalName(tld)
			if dns.IsSubDomain(tld, root) || dns.IsSubDomain(root, tld) {
				return fmt.Errorf("dnsedge: the served root %s and WhoDis's tld %s overlap", root, tld)
			}
		}
	}
	return nil
}

// Builds dnsedge from options (see the file header): nil and no error while the switch is off, and an error,
// with nothing left running, for an edge that cannot start.
func newConnectDnsEdge(ctx context.Context, options *connectDnsEdgeOptions) (*connectDnsEdge, error) {
	if !options.enabled {
		return nil, nil
	}
	if options.dnsErr != nil {
		return nil, fmt.Errorf("dnsedge: dns.yml: %w", options.dnsErr)
	}
	if options.dns == nil {
		return nil, errors.New("dnsedge: no dns.yml")
	}
	if options.dns.Signer.Socket == "" {
		return nil, errors.New("dnsedge: dns.yml names no signer.socket, and connect never holds the zsk (owner decision 809)")
	}
	if err := checkConnectDnsEdgeRoots(options.dns.Roots, options.whoDisTlds); err != nil {
		return nil, err
	}
	if options.dataDirectory == "" {
		return nil, errors.New("dnsedge: WARP_DATA is not set, so the block has nowhere to keep its snapshot")
	}
	if options.block == "" {
		return nil, errors.New("dnsedge: WARP_BLOCK is not set, so the block's snapshot has no directory")
	}
	if options.apiUrl == "" {
		return nil, fmt.Errorf("dnsedge: %s is not set, so the block has no feed", sidecarhost.DnsUrlEnvName)
	}
	if options.bearerErr != nil {
		return nil, fmt.Errorf("dnsedge: %s: %w", dnshost.HostCredentialFileName, options.bearerErr)
	}
	deps := &dnshost.HostDeps{}
	if options.deps != nil {
		copied := *options.deps
		deps = &copied
	}
	if deps.Bearer == "" {
		deps.Bearer = options.bearer
	}
	host := options.serviceHost
	if host == nil {
		host = sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{})
		// dnsedge holds no Redis or Postgres handle at all (I-12)
		host.Redis = nil
	}
	settings := &dnshost.HostSettings{
		Dns:               options.dns,
		ApiUrl:            options.apiUrl,
		SnapshotDirectory: filepath.Join(options.dataDirectory, connectDnsEdgeDataDirectoryName, options.block),
	}
	if options.host != "" {
		settings.Host = options.host
		settings.Block = options.block
	}
	engine, err := dnshost.NewEdgeHost(ctx, host, settings, deps)
	if err != nil {
		engine.Close()
		return nil, err
	}
	edgeHost, ok := engine.(*dnshost.EdgeHost)
	if !ok {
		engine.Close()
		return nil, errors.New("dnsedge: the edge host is not an edge host")
	}
	return &connectDnsEdge{edgeHost: edgeHost, host: host, roots: slices.Clone(options.dns.Roots)}, nil
}

// The decoder's handler for the UDP 53 socket conn: ConnectHandlerSettings.DnsOtherHandler, and each lb_alt
// whodis group's (front_dns.go).
func (self *connectDnsEdge) DnsOtherHandler(conn net.PacketConn) func(query []byte, addr net.Addr) {
	return self.edgeHost.DnsOtherHandler(conn)
}

// The zone's served roots, dns.yml's.
func (self *connectDnsEdge) Roots() []string {
	return slices.Clone(self.roots)
}

// Answers the lb_alt front's TCP 53 on listener until it closes or dnsedge closes (W9; front_dns.go): each
// connection admitted under dns.yml's tcp caps and answered query by query.
func (self *connectDnsEdge) ServeTcp(listener net.Listener) error {
	return self.edgeHost.Serve(listener)
}

// The rollout proof the block's /status carries beside connect's own status (dnshost's RolloutStatusHeaders).
func (self *connectDnsEdge) StatusHeaders(headers http.Header, request *http.Request) {
	self.edgeHost.RolloutStatusHeaders(headers, request)
}

// Stops new TCP work; the decoder's queries are answered until Close.
func (self *connectDnsEdge) Drain() {
	self.edgeHost.Drain()
}

// Stops answering, writes the local snapshot and lets its directory go.
func (self *connectDnsEdge) Close() {
	self.edgeHost.Close()
}

// /status, with dnsedge's rollout proof beside connect's own status while dnsedge runs.
func connectStatusWithDnsEdge(dnsEdge *connectDnsEdge, status http.HandlerFunc) http.HandlerFunc {
	if dnsEdge == nil {
		return status
	}
	return func(writer http.ResponseWriter, request *http.Request) {
		dnsEdge.StatusHeaders(writer.Header(), request)
		status(writer, request)
	}
}

// The block's host as the lb inventory names it: WARP_HOST matched to the vault's services.yml as the mover's
// inventory matches it, the inventory name or it qualified by the services domain, or WARP_HOST itself where no
// inventory host matches, as on a local run. Empty with no WARP_HOST.
func connectDnsEdgeInventoryHost(ctx context.Context, warpHost string, load func() ([]byte, error)) string {
	if warpHost == "" {
		return ""
	}
	loadCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	inventory := newEdgeInventory(loadCtx, warpHost, 0, load)
	select {
	case <-inventory.Loaded():
	case <-ctx.Done():
		return warpHost
	}
	if localHost, ok := inventory.LocalHost(); ok {
		return localHost.Host
	}
	return warpHost
}

// dnsedge's options from the process: sidecar.yml's switch, config's dns.yml, WARP_DATA, WARP_HOST and
// WARP_BLOCK, UR_DNS_URL, connect's vault for the class's bearer and the lb inventory, and handlerSettings'
// WhoDis tlds. Nothing beyond the switch is read while it is off.
func connectDnsEdgeOptionsFromEnv(ctx context.Context, handlerSettings *ConnectHandlerSettings) *connectDnsEdgeOptions {
	options := &connectDnsEdgeOptions{enabled: server.CurrentSidecarConfig().Dnsedge()}
	if !options.enabled {
		return options
	}
	options.dns, options.dnsErr = dnshost.LoadHostDnsSettings()
	options.whoDisTlds = append([]string{}, handlerSettings.ListenDnsTlds...)
	options.dataDirectory = os.Getenv("WARP_DATA")
	options.apiUrl = os.Getenv(sidecarhost.DnsUrlEnvName)
	options.block = os.Getenv("WARP_BLOCK")
	options.host = connectDnsEdgeInventoryHost(ctx, os.Getenv("WARP_HOST"), loadVaultServicesYaml)
	options.bearer, options.bearerErr = func() (string, error) {
		resource, err := server.Vault.SimpleResource(dnshost.HostCredentialFileName)
		if err != nil {
			return "", err
		}
		data, err := resource.BytesE()
		if err != nil {
			return "", err
		}
		return dnsservice.LoadDnsInternalCredential(data)
	}()
	return options
}

// Builds dnsedge for a connect block from its process (see the file header), logging what it starts.
func startConnectDnsEdge(ctx context.Context, handlerSettings *ConnectHandlerSettings) (*connectDnsEdge, error) {
	dnsEdge, err := newConnectDnsEdge(ctx, connectDnsEdgeOptionsFromEnv(ctx, handlerSettings))
	if err != nil {
		return nil, err
	}
	if dnsEdge != nil {
		glog.Infof("[connect]dnsedge answers the zone's queries on the dns listeners\n")
	}
	return dnsEdge, nil
}
