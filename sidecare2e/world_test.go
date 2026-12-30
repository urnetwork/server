//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The world every e2e scenario runs in (e2e-world; the owner's end-to-end tests of 2026-11-21): every server service
// of sidecar's in the test process, each on its real stores, with real sidecar clients enrolled in several networks.
// It builds on sidecart3's T3World and the hosts e2e-hosts-in-process made runnable in one process, rather than beside
// them:
//
//	stores    the T3World's Net: server.DefaultTestEnv's Postgres database and leased Redis, migrations applied, and
//	          file clusters in buckets of the world's own on the local stack's MinIO; every block holds those clusters
//	          and that Redis, as production's blocks share the site's
//	api       T3Api, server's api and oauth in process, with api's installs over its gate cache (the sequencer, the
//	          exchange's scopes, approvals, dns scopes, the smtp routes' §8 checks, edge logins, rev/'s store, the
//	          issuer's worker, and §8.10's contract gate when WorldSettings.AclContractGate turns sidecar.yml's switch
//	          on), the sequencer and rev/'s store spending on api's own write budget over the world's Redis, which
//	          reports beside each block's (T3WorldSettings.ApiWriteBudget), and api's internal gate surface on the
//	          world's throwaway bearers (ServeInternalGate), as a block reaches api, its routes api's main serves there:
//	          the quota surface, the projection, the edge clients, abuse notices, identity clients and the report key,
//	          which answers from the report seal key source the T3World's api installs over its gate cache, gkm at the
//	          world's gkm block
//	exchange  server's exchange and its connect handler on loopback, which every sidecar's and edge client's connect
//	          client dials, with sidecar.yml's push switch on, so each sidecar's client hears its hints from the
//	          exchange's resident publisher as in production (WorldSettings.Push)
//	blocks    each new service's block through its own exported Run, on a listener the OS picks, its routes served at
//	          its origin through T3Api.ServeService by the world's lb (worldLb: http over loopback to the block, with
//	          X-UR-Forwarded-For set as warp's nginx sets it), and its direct ports on listeners of their own:
//	          tlsedge's TLS behind its PROXY listener, smtpedge's and mxedge's SMTP, dnsedge's DNS on TCP and UDP
//	reports   mxedge's platform listener with its report intake as mxedge's main composes it
//	          (world_report_intake_test.go), TCP 25 at an lb interface of its own (W4): a report at a network's token
//	          is tied to the network by its zone's row, counted, and its raw bytes sealed to the network mail key, which
//	          the intake reads from api's report-key route on the platform listener's own bearer
//	quota     every block's Quota reads and writes server's ledgers through api's internal quota surface on its own
//	          bearer (quotahost's api-backed HostQuota), each network funded by a transfer balance of server's
//	edges     tlsedge, smtpedge and mxedge's router hold their K platform clients in urnetwork-edge, a network the world
//	          makes: each run's server.PlatformClientSource asks api's edge client route on the edge bearer for each
//	          client's jwt and sockets token, under the world's edge.yml, and sidecar.EdgeClientPool opens the clients
//	          on the exchange, their Finds and registrations at sockets' origin, so each edge reads ready as in
//	          production
//	clients   sidecart3's T3Network and T3Device: full sidecar.Sidecar cores on memory instances, enrolled through
//	          T3Api from their owners' auth keys, Online on the exchange, their service origins at the blocks
//	keys      each device's real key client at gkm's block, its network's KeyDelivery group client, and its
//	          EvsClient over it, the config repo's heads on evs and each network bootstrapped by its first owner's
//	          follower, as ur daemon composes them (sidecart3's world_keys.go, T3WorldSettings.FakeGkm off): each repo's
//	          group forms at gkm, and a joining device takes the config repo's key by the late delivery gkm's hint by
//	          sidecar id asks for. WorldSettings.FakeGkm runs the T3World's FakeGkm instead, its deliveries reaching each
//	          device and the config heads in memory, for a scenario built on it (the it bridge case forms its config
//	          group there). gkm's reconciler asks a repo's writers for a new key once a device or a member left, as the
//	          taskworker runs it (world_gkm_reconciler_test.go)
//
// Every block verifies service tokens and rev/ under the T3World's svc- verifier and reads its authorization state from
// a gate cache the world's syncs wait on (T3World.AddGate), so a statement's filer knows the block holds it before a
// device acts. What a block reads from vault in production, the world makes: the svc- key and access-token key
// (T3World), evs's receipt keys, sockets' ticket keys, smtpedge's X-UR-Ref keys, the dns API's bearer digests, the
// edge's bearer and ZSK, the dns root's KSK window, mxedge-platform's certificate, mcp's seal secret, and each internal
// gate caller's bearer with api's digests of them. The blocks run under pro.yml's sidecar limits the T3World sets
// (§20.4's Community column by default) and a sidecar.yml that opens every service's gate to every network.
//
// What stays a fake, each because the test stack cannot give the real part, named where it is built:
//
//   - the clock check (evs): chronyd on warp's services network, which no test host runs and nothing may be fetched to
//     run; sidecartest's FakeClockCheck answers an offset of zero;
//   - the DNS above the world's root: the world's DNS is authoritative only under zone.e2e.example., signed under the
//     KSK the world made, and no chain from IANA's root keys reaches it, so the world signs ".", "example." and
//     "e2e.example." itself, each holding its children's DS, the last its root KSK's (world_mail_dns_test.go).
//     smtpedge's resolver validates a network's MX, its mail host's address and its TLSA from that parent chain's
//     anchor, every answer under the root the dns edge's own, and a sending device's DANE validates under the same
//     anchor;
//   - the internet: one internet sender, sender.example., a zone the world signs under "example." with its SPF, DKIM
//     key, DMARC record, MTA address, MX and that MX's TLSA, and its MTA's reverse zone under "arpa." and
//     "in-addr.arpa." with the MTA's PTR (world_mail_dns_test.go), so a receiver's checks of its mail read real
//     verdicts; its MX, a sidecartest ScriptedMx that smtpedge's dialer reaches in process, takes a network's mail to
//     the domain, end to end under TLS held to that TLSA;
//   - smtpedge's MX world for every other name: sidecartest's MxWorld answers the sending address's HELO name and PTR,
//     which no zone of the world serves, and dials an MX off the router's interfaces, which a sending address's
//     SO_MARK reaches in production. An MX on the world's lb interface is mxedge's router's, which smtpedge reaches
//     over the LAN splice to the router's LAN listener (router_interfaces, router_lan; D-SMTP-13), as production's
//     sending host does;
//   - a sending device's composition (world_mail_send_test.go): built as a desktop's ur daemon builds it, but its
//     DANE anchor is the world's above, its own DoH, which TL2's and TL3's lookups and DKIM's answers take, asks the
//     world's dns edge, since public resolvers know no .example name, and its DKIM keys' keychain is a map in the
//     test, since a Sidecar's keychain is not reachable outside its package;
//   - a person's approval (worldDeviceGate): §16.6's stock gate holds an alias's creation and a mail send to another
//     network for a person's decision on another approval-capable device, and the world composes no approver, so a
//     stand-in in front of the stock gate runs the one use as that decision would, counted. A bridge exposure is not
//     among them: the stock gate passes a route or map the document's standing rule covers
//     (approval-gate-standing-exposures, sidecar 99d7f101 to e1c83b88), and since e2e-it-bridge-standins-out (server
//     364e538cd to 6ec049aca) every bridge filer runs the stock gate alone;
//   - a receiver's lookups (World.StartMail): its reception-time checks (SPF, DKIM, DMARC, PTR) and mail.strict's
//     chain ask the world's DNS above through MailReceiveSettings.ResolverFactory, under the same anchor, where
//     production's receiver asks public resolvers over a DohCache of its own, which a receiver in a test binary refuses
//     (ErrMailReceiverPublicResolver), so no test queries them from the test host. A name under the world's root is
//     answered as the dns edge signs it, and the internet sender's domain and its MTA's PTR as the world's zones for
//     them hold them, so their checks read pass or fail; any other outside name gets no answer, which reads temperror
//     and refuses no mail (§15.5, D-MAIL-14);
//   - smtpedge's proof verifier: sidecartest's FakeSmtpProofVerifier, beside FakeSmtpProver, since a real proof costs
//     seconds of a core for each part. The mail with the internet of a person who has only ur
//     (user_terminal_mail_internet_test.go) is proven and checked for real;
//   - mxedge's router's PTR and host lookups: they answer nothing, since the test stack serves no in-addr.arpa zone and
//     resolves no public name;
//   - the platform report intake's lookups of a reporter's DKIM key (world_report_intake_test.go): they ask the world's
//     DNS above as a receiver's checks do, where production's intake asks the process's resolver, which a test may not
//     send to the public resolvers, so the internet sender's reports verify under its zone's key;
//   - a reporter's address: api reads dns.yml once a process, and the test stack's config holds none, so api's zones
//     take dns.yml's defaults, whose root_records give no root a report host (report_mx); no zone of the world names a
//     rua, and a report goes to its network's report token as its zone's row holds it (worldNetworkReportToken), the
//     address a rua would name;
//   - §13.8's certs worker and its ACME CA: a device's issued certificate row is written as the worker writes it
//     (World.IssueTlsCertificateRow), on the device's own key, and no chain is issued, so a visitor to a published name
//     is shown the device's self-signed leaf on that key.
//
// The dns edge's lb probes are real: the dns API's lb inventory is the world's router interface, whose tlsedge ports
// and TCP 25 reach tlsedge and mxedge's router behind the lb's PROXY header, and an IPv6 interface off the router list,
// whose tlsedge ports reach tlsedge (world_lb_test.go); a published name's A and AAAA answer the interfaces whose
// probes pass, once api's sync after the publish wrote its zone's * edge records (§12.7), and a mail host's address is
// answered only once its router interface's banner probe passed, which the mail step's resolution reads; api's
// sequencer and rev/ store spend on api's own write budget; and gkm's hint writer resolves sidecar ids through api's
// internal route on the block's gkm bearer, as production's block does (WorldSettings.GkmHintResolver). A device's
// §16.6 approval gate is the stock one (World.InstallApprovalGate), which takes a tls/ or smtp/ listen, and a bridge
// route or map, under a standing grant with nothing filed; a device's socket component runs for the world's life,
// whatever step started it (StartSockets); a network's label takes its zone's serial when it is drawn, so tlsedge
// routes it from the map; a member's consented device deposits in its member's mailbox, which its write there implies
// (QD-1173); and a mailbox's reader ingests each deposit at the deposit's hint, nothing waking its ingest.
//
// Process-wide state, so one world runs at a time and its Close puts each back: the T3World's (sidecar.yml, pro.yml's
// limits, oauth's issuer and keys, WARP_DOMAIN, api's installs, the smtp routes' §8 checks among them), pro.yml's pro:
// limits, api's dns.yml root, evs.yml, mcp's seal secret and McpResource, and the T3Api's internal gate handler. mcp's
// /status latch is router's global one, so the world runs one mcp.

package sidecare2e

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/gkmservice"
	"github.com/urnetwork/sidecar/mxedgeservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/evshost"
	"github.com/urnetwork/server/mcp"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/sidecart3"
)

// The blocks a world runs, by name.
const (
	WorldBlockEvs            = "evs"
	WorldBlockGkm            = "gkm"
	WorldBlockSockets        = "sockets"
	WorldBlockTlsedge        = "tlsedge"
	WorldBlockSmtpedge       = "smtpedge"
	WorldBlockMxedge         = "mxedge"
	WorldBlockMxedgePlatform = "mxedgeplatform"
	WorldBlockDns            = "dns"
	WorldBlockDnsedge        = "dnsedge"
	WorldBlockMcp            = "mcp"
)

// Every block, in the order a world starts them: the dns API before the edge that feeds from it.
func WorldBlockNames() []string {
	return []string{
		WorldBlockEvs,
		WorldBlockGkm,
		WorldBlockSockets,
		WorldBlockTlsedge,
		WorldBlockSmtpedge,
		WorldBlockMxedge,
		WorldBlockMxedgePlatform,
		WorldBlockDns,
		WorldBlockDnsedge,
		WorldBlockMcp,
	}
}

// What a world runs with (QD-702): every count, bound and name it uses.
type WorldSettings struct {
	// The case's shared close (case_close_test.go), which listens to the world from its start: nil runs none.
	CaseClose *caseClose
	// The T3World the stores, api, oauth, exchange and clients are. nil: its defaults, with every service's gate
	// opened on sidecar.yml (NewWorld sets SidecarYaml, FakeGkm and KeyResyncInterval whatever this holds).
	T3 *sidecart3.T3WorldSettings
	// The blocks' names, roots, credentials' windows and waits, as e2e-hosts-in-process's harness has them. nil:
	// defaultE2eHostsSettings.
	Hosts *e2eHostsSettings
	// The blocks the world starts, by name: every one.
	Blocks []string
	// What each block must answer on /status before the world is made, by name: ready, or merely up for a block whose
	// readiness waits on a part the world does not give it yet (the smtpedge's platform clients). A block named
	// nowhere must be ready.
	StartStatus map[string]string
	// M, the networks AddNetworks makes, and N, the sidecars each enrolls.
	NetworkCount      int
	ClientsPerNetwork int
	// The storage format evs's block runs as, which evs.yml names (QD-854): format 2, as every store.
	EvsInstanceFormat uint32
	// sidecar.yml's acl_contract_gate switch (ACL-M4-01): on, connect's CreateContract consults §8.10's contract gate,
	// which the T3World installs over api's gate cache as api's process does when the switch is on at its start. false,
	// as production ships the switch.
	AclContractGate bool
	// Whether InstallApprovalGate gives a device its own classifier as the gate's automatic decision, as ur daemon does.
	// false, so a tainted request waits for its person.
	AutoApprovals bool
	// The bytes of each internal gate caller's bearer: the format's (server.DefaultInternalGateSettings).
	InternalGateBearerByteCount int
	// How long a block may take to stop, its Run returning, when the world closes or chaos stops it.
	StopTimeout time.Duration
	// The host every edge block's platform clients name, as edge.yml lists it, and the environment api derives their
	// ids under: plain names of the world's own.
	EdgeHost        string
	EdgeEnvironment string
	// How long a helper waits out api's 429 on a base or statement past §7.9's limits, its retry_after, before it
	// gives up: a base a minute, so past one minute.
	RateLimitWaitTimeout time.Duration
	// How many of each sidecar's newest log lines the world keeps for a stalled phase's dump (FailProgress).
	DumpLogLineCount int
	// sidecar.yml's push switch and the exchange's EnableSidecarPush, as connect's process reads the switch at its
	// start: each sidecar's client hears its hints from the exchange's resident publisher (§6.8). true.
	Push bool
	// Whether gkm's hint writer resolves sidecar ids through api's internal route on the block's gkm bearer, as
	// production's block does (server.SidecarIdentityClientsResolver), so a hint by sidecar id reaches its sidecar's
	// client: true. false gives the block no resolver, so it loses every hint by sidecar id.
	GkmHintResolver bool
	// Records what evs's block tells its operator: each request's transfer, each usage batch and each over-limit list it
	// reads (sidecart3.NewEvsUsageRecorder), and fails those calls where a test arms it. nil: nothing recorded.
	EvsUsage *sidecart3.EvsUsageRecorder
	// How long evs's block gathers usage before it reports it (sidecar.QuotaUsageBatcherSettings.WindowTimeout), for a
	// case that reads the ledger after each of many writes. 0: production's.
	EvsUsageWindow time.Duration
	// How long evs's block, as it stops, waits for the replaced content that falls due (evsservice.PurgerSettings.
	// DrainTimeout): a second, which leaves the rest in the world's own buckets, and they go with the world. 0:
	// production's, over a minute, for a case that stops evs and then holds a stored count, a charge for it or the stores'
	// own objects to a figure. A case that reads them only while evs runs needs none: the wait is a stop's alone.
	EvsPurgeDrainTimeout time.Duration
	// What evs's block counts by how long it has taken a network's writes (evsservice.QuotaGateSettings.Clock), for a case
	// that moves its devices' clock alone past a session claim's term. nil: production's.
	EvsQuotaClock sidecar.Clock
	// How far ahead of its own clock evs's block takes a device's statements (evsservice.EvsSettings.PushTimeBound and
	// SealTimeBound), for a case that moves its devices' clock alone and has them write on. 0: production's.
	EvsTimeBound time.Duration
	// What the loops that allot every block its writes run with (World.AllotWrites): nil takes production's.
	WriteBudget *evsservice.BudgetLoopSettings
	// What gkm's reconciler runs with, which every world with gkm's block runs as the taskworker does
	// (world_gkm_reconciler_test.go): nil takes production's.
	GkmReconciler *gkmservice.GkmReconcilerSettings
	// TCP to a Team's own direct MX as the internet reaches it, for a case that stands in for the internet: mxedge's
	// router then runs its prober (mxedgehost.RouterDeps.DirectMxStore), paced by DirectMx where a case names one. nil
	// runs none, since no device of a world has a public address.
	DirectMxDial func(ctx context.Context, address netip.AddrPort) (net.Conn, error)
	DirectMx     *mxedgeservice.MxDirectMxSettings
	// An opt-in bounded mxedge receiver wake hold with its native identity resolver.
	MailWakeHold time.Duration
	// A local mirror of the listing feeds that mxedge's router refuses senders by. Empty reads no feed.
	MailListingDirectory string
	// Supplies the router's own dialer for a startup Find while the receiver is absent.
	mailWakeDialReady chan *sidecar.SocketEdgeDialer
	// Whether the world's keys are the T3World's FakeGkm, its deliveries reaching each device and the config repo's
	// heads in memory, for a scenario built on it (the it bridge case forms its config group there): false, so each
	// device's key client is its real KeyDelivery one at gkm's block, the config heads on evs and each
	// network bootstrapped by its first owner's follower, as ur daemon composes them. NewWorld sets
	// T3WorldSettings.FakeGkm from this whatever T3 holds.
	FakeGkm bool
	// Each sidecar's gkm hint resync on real keys (T3WorldSettings.KeyResyncInterval): 0, the sidecar's own hourly one,
	// since the hints reach every sidecar.
	KeyResyncInterval time.Duration
	// pro.yml's pro: sidecar: block for the world's life, beside the T3World's tier (§20.4's Community column), so a
	// network a scenario makes Pro runs under Pro's numbers: §20.4's Pro column. nil leaves the process's, where every
	// Pro limit reads zero. sidecar_abuse:'s keys are every tier's and the T3World's. The world's hosted networks run
	// under them too, since a compute plan includes Pro; a number a scenario sets in T3.SidecarLimits alone holds for
	// those networks as well (worldProLimits).
	ProSidecarLimits map[string]int64
	// The world's router lb interface (world_lb_test.go): its inventory name and its address, a documentation address,
	// and the source the dns edge's probes come from as the lb's PROXY header names it.
	LbName        string
	LbAddress     netip.Addr
	LbProbeSource netip.AddrPort
	// The world's second lb interface, IPv6 alone and off §19.5's router list, so a published name's AAAA answers an
	// address the edge's probes reach and the mx hosts' answers stay the router's: its inventory name, its address, a
	// documentation address, and the IPv6 source the probes come from. A zero address leaves it out.
	LbIpv6Name        string
	LbIpv6Address     netip.Addr
	LbIpv6ProbeSource netip.AddrPort
	// Puts the IPv6 interface on §19.5's router list as well, since production's routers have both families: mx hosts
	// answer its address as their AAAA, its TCP 25 reaches mxedge's router, and the mail records check of StartDnsHosts
	// reads it as the routers' own, in place of a zero WorldDnsHostsSettings.RouterIpv6. Off, an mx host has no AAAA.
	LbIpv6Router bool
	// mxedge-platform's own lb interface, the report host's (W4: an lb stream port maps to one service), whose TCP 25 the
	// lb hands the platform listener behind its PROXY header: a documentation address, none of the others, and off the
	// dns API's inventory, as the report host's address is dns.yml's and no edge row's. A zero address leaves it out.
	PlatformLbAddress netip.Addr
	// Who reaches mxedge's LAN listener (mxedge.yml's lan_sources), smtpedge's splice to an MX on the router's own lb
	// interface (D-SMTP-13): the loopback smtpedge's block dials it from.
	MxLanSources []netip.Prefix
	// The retry_after smtpedge's gate answers TRY_LATER with while a network's facts load (smtpedge.yml's
	// gate_retry_timeout, 60 s in production): a gate's facts load at a network's first preamble, so its first send
	// is always held once, and the world's sidecars run on real time.
	SmtpGateRetryTimeout time.Duration
	// The retry_after smtpedge answers TRY_LATER with when it reached no MX of a domain for now (smtpedge.yml's
	// mx_retry_timeout, 5 min in production): a send whose dial falls while chaos restarts mxedge's router is held so
	// long, and the world's sidecars run on real time.
	SmtpMxRetryTimeout time.Duration
	// How long smtpedge backs off an MX host whose banner answered 421 (smtpedge.yml's mx_banner_backoff, 5 min in
	// production), which mxedge's router may answer while chaos restarts it.
	SmtpMxBannerBackoffTimeout time.Duration
	// A fixture verifier for each SMTP edge run. Nil uses the world's usual fake proof verifier.
	SmtpFixtureVerifier func(context.Context) sidecar.SmtpProofVerifier
	// An optional private MX world shared by the SMTP edge and the sending device's resolver.
	SmtpFixtureMx *sidecartest.MxWorld
	// Whether the world's private Internet MX also sends verified feedback-loop reports.
	mailFeedbackLoop bool
	// Whether the platform listener asks api of each role mail if it is a notice, as mxedge's does where its host holds the
	// platform listener's bearer.
	roleMailNotices bool
	// Wraps each stream tlsedge opens to a listener, for a scenario that reads what the edge passes on. nil leaves it.
	TlsEdgeStream worldTlsEdgeStream
	// How long tlsedge's block, as it stops, lets open streams go on before it resets them
	// (tlsedgeservice.TlsEdgeSettings.DrainTimeout), for a case that restarts it under a stream nobody closes. 0:
	// production's 600 s, past what a Stop or a Restart waits for.
	TlsEdgeDrainTimeout time.Duration
	// How the world signs the DNS path above its root (world_mail_dns_test.go).
	Dnssec *worldDnssecSettings
	// Changes the world's dns.yml, which the dns blocks start with and World.StartDnsHosts gives api: a report host,
	// sending addresses, a reverse zone. nil leaves the harness's.
	AdjustDns func(settings *dnsservice.DnsSettings)
	// What tlsedge binds paying visitors on. nil: a block with no charge keys mounted, which binds none.
	TlsEdgeCharge *worldTlsEdgeCharge
	// Extra lines indented under sidecar in sidecar.yml. Defaults declare the authorization features of the shared
	// build. A scenario can replace these lines to model a different feature declaration.
	SidecarYamlLines []string
}

// §20.4's Pro column, pro.yml's pro: sidecar: keys: what a network a scenario makes Pro runs under.
func DefaultWorldProSidecarLimits() map[string]int64 {
	kib := int64(1024)
	mib := 1024 * kib
	gib := 1024 * mib
	return map[string]int64{
		"storage":                     20 * gib,
		"dns_entries":                 200,
		"tls_endpoints":               20,
		"config_admissions":           500,
		"config_statements_per_min":   60,
		"config_statements_burst":     600,
		"config_statements_per_day":   2000,
		"config_bases_per_min":        1,
		"config_bases_per_day":        200,
		"store_weight":                4,
		"evs_drops_per_day":           100,
		"acl_rules":                   500,
		"acl_groups":                  1,
		"acl_requests":                1,
		"acl_approvers_two":           0,
		"acl_network_shares":          1,
		"smtp_connections_per_day":    200,
		"smtp_bytes_per_day":          gib,
		"smtp_recipients_per_message": 50,
		"smtp_recipients_per_day":     1000,
		"smtp_message_bytes":          25 * mib,
		"smtp_burst":                  50,
		"smtp_burst_window":           int64(10 * time.Minute / time.Millisecond),
		"smtp_concurrent_connections": 4,
		"mail_inbound_message_bytes":  50 * mib,
		"mail_burners_active":         500,
		"mail_burner_creates_per_day": 50,
		"tls_endpoint_concurrent":     2048,
		"tls_endpoint_new_per_s":      200,
		"tls_endpoint_mbit_per_s":     200,
	}
}

// The Pro limits the world installs: ProSidecarLimits, with each number the scenario changed in T3.SidecarLimits and
// left at its default here. A scenario that sets one admission rate for its networks gets it on either store.
func worldProLimits(settings *WorldSettings) map[string]int64 {
	limits := maps.Clone(settings.ProSidecarLimits)
	if settings.T3 == nil || settings.T3.SidecarLimits == nil {
		return limits
	}
	defaults, proDefaults := sidecart3.DefaultT3WorldSidecarLimits().LimitKeyValues, DefaultWorldProSidecarLimits()
	for key, value := range settings.T3.SidecarLimits.LimitKeyValues {
		current, ok := limits[key]
		if ok && value != defaults[key] && current == proDefaults[key] {
			limits[key] = value
		}
	}
	return limits
}

// The defaults: every block, two networks of three sidecars.
func DefaultWorldSettings() *WorldSettings {
	return &WorldSettings{
		Hosts:                       defaultE2eHostsSettings(),
		Blocks:                      WorldBlockNames(),
		StartStatus:                 map[string]string{},
		NetworkCount:                2,
		ClientsPerNetwork:           3,
		EvsInstanceFormat:           sidecar.EvsRepoFormat2,
		EvsPurgeDrainTimeout:        time.Second,
		AclContractGate:             false,
		InternalGateBearerByteCount: server.DefaultInternalGateSettings().BearerByteCount,
		StopTimeout:                 90 * time.Second,
		EdgeHost:                    "e2e-edge-1",
		EdgeEnvironment:             "e2e",
		RateLimitWaitTimeout:        3 * time.Minute,
		DumpLogLineCount:            40,
		Push:                        true,
		GkmHintResolver:             true,
		FakeGkm:                     false,
		KeyResyncInterval:           0,
		ProSidecarLimits:            DefaultWorldProSidecarLimits(),
		LbName:                      "e2e-lb-1",
		LbAddress:                   netip.MustParseAddr("192.0.2.80"),
		LbProbeSource:               netip.MustParseAddrPort("203.0.113.53:40053"),
		LbIpv6Name:                  "e2e-lb-2",
		LbIpv6Address:               netip.MustParseAddr("2001:db8::80"),
		LbIpv6ProbeSource:           netip.MustParseAddrPort("[2001:db8:53::53]:40053"),
		PlatformLbAddress:           netip.MustParseAddr("192.0.2.81"),
		MxLanSources:                []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
		SmtpGateRetryTimeout:        2 * time.Second,
		SmtpMxRetryTimeout:          2 * time.Second,
		SmtpMxBannerBackoffTimeout:  2 * time.Second,
		Dnssec:                      defaultWorldDnssecSettings(),
		SidecarYamlLines:            []string{worldAuthFeaturesForBuild()},
	}
}

// The two answers StartStatus may ask of a block's /status.
const (
	worldStatusReady = "ready"
	worldStatusUp    = "up"
)

// sidecar.yml as a world puts it: preview_networks, every service's gate open to every network, evs's with the env's
// one block, replaced and dropped content deleted as released unless a line of extraLines says otherwise, urnetwork_edge the edges' clients' network, the push switch when push is on, the contract gate's when
// the world turns it on, and the scenario's extra lines.
func worldSidecarYaml(urnetworkEdge server.Id, push bool, aclContractGate bool, extraLines []string) func(previewNetworkIds []string) string {
	return func(previewNetworkIds []string) string {
		lines := []string{
			"sidecar:",
			"  preview_networks: [" + strings.Join(previewNetworkIds, ", ") + "]",
			"  evs: {enabled: true, percent: 100, blocks: 1}",
			"  gkm: {enabled: true, percent: 100}",
			"  sockets: {enabled: true, percent: 100}",
			"  tlsedge: {enabled: true, percent: 100}",
			"  mxedge: {enabled: true, percent: 100}",
			"  smtpedge: {enabled: true, percent: 100}",
			"  dns: {enabled: true, percent: 100}",
			"  urnetwork_edge: " + urnetworkEdge.String(),
		}
		if !slices.ContainsFunc(extraLines, func(line string) bool { return strings.HasPrefix(line, "  format2:") }) {
			lines = append(lines, "  format2: {purge: on, drop: on}")
		}
		if push {
			lines = append(lines, "  push: {enabled: true}")
		}
		if aclContractGate {
			lines = append(lines, "  "+server.SidecarSwitchAclContractGate+": {enabled: true}")
		}
		lines = append(lines, extraLines...)
		return strings.Join(lines, "\n") + "\n"
	}
}

// See the file's header. Safe for concurrent use once made.
type World struct {
	t           testing.TB
	settings    *WorldSettings
	t3          *sidecart3.T3World
	credentials *e2eCredentials
	// each internal gate caller's bearer, which api's verifier holds the digest of
	bearers map[server.InternalGateCaller]string
	// urnetwork-edge, the edges' clients' network
	urnetworkEdge server.Id
	// the case's bound from the world's start
	caseDeadline time.Time
	// GET /status with no connection kept
	statusClient *http.Client
	// the lb's connections to the blocks
	lbTransport *http.Transport
	// mxedge's LAN listener's loopback address, fixed for the world's life since smtpedge's config names it
	// (router_lan), and the DNSSEC path above the world's root (world_mail_dns_test.go)
	mxLanAddress netip.AddrPort
	dnssec       *worldDnssec
	// what the platform listener's intakes answered across its runs (world_report_intake_test.go)
	reportOutcomes *worldReportOutcomes
	// what evs tells of its transfers and its batches; nil where nothing records it
	evsUsage *sidecart3.EvsUsageRecorder
	// what each device asked of evs (world_evs_requests_test.go)
	evsRequests *worldEvsRequests

	// the loops that allot the blocks their writes, and the drive that wears by them (world_write_budget_test.go)
	writeBudgetLock sync.Mutex
	stopWriteBudget func()
	// nil in a world without gkm
	gkmReconciler *worldGkmReconciler
	drive         *worldDrive

	blocks []*worldBlock

	// each sidecar's newest log lines, by its name, at most DumpLogLineCount
	logLock         sync.Mutex
	sidecarLogLines map[string][]string

	// the devices whose socket component runs (StartSockets)
	socketsLock    sync.Mutex
	socketsStarted map[*sidecart3.T3Device]bool

	stateLock sync.Mutex
	networks  []*WorldNetwork
	// what Close undoes, newest first
	closes []func()
	closed bool
}

// A world on the private stores and the local stack's MinIO, inside a TestEnv that applies the migrations: every
// block of settings.Blocks started and answering as StartStatus asks. Closed at t's end, or by Close. settings nil
// takes the defaults.
func NewWorld(t testing.TB, settings *WorldSettings) *World {
	t.Helper()
	if settings == nil {
		settings = DefaultWorldSettings()
	}
	hostsSettings := settings.Hosts
	if hostsSettings == nil {
		hostsSettings = defaultE2eHostsSettings()
	}
	self := &World{
		t:              t,
		settings:       settings,
		urnetworkEdge:  server.NewId(),
		caseDeadline:   hostsSettings.caseDeadline(t),
		statusClient:   &http.Client{Transport: &http.Transport{DisableKeepAlives: true}},
		lbTransport:    &http.Transport{DisableCompression: true},
		reportOutcomes: newWorldReportOutcomes(),
		evsUsage:       settings.EvsUsage,
		evsRequests:    newWorldEvsRequests(),
	}
	useWorldPlaces(t)
	t.Cleanup(self.Close)
	if self.evsUsage == nil && settings.CaseClose != nil {
		// a case's close holds what each network drew to what evs says crossed it
		self.evsUsage = sidecart3.NewEvsUsageRecorder(nil)
	}

	t3Settings := settings.T3
	if t3Settings == nil {
		t3Settings = sidecart3.DefaultT3WorldSettings()
	} else {
		copied := *t3Settings
		t3Settings = &copied
	}
	t3Settings.SidecarYaml = worldSidecarYaml(self.urnetworkEdge, settings.Push, settings.AclContractGate, settings.SidecarYamlLines)
	t3Settings.FakeGkm = settings.FakeGkm
	t3Settings.KeyResyncInterval = settings.KeyResyncInterval
	// api spends on a budget of its own over the world's Redis, as its process does, never the Net's fake
	t3Settings.ApiWriteBudget = true
	exchangeSettings := sidecart3.DefaultExchangeSettings()
	if t3Settings.Exchange != nil {
		copied := *t3Settings.Exchange
		exchangeSettings = &copied
	}
	if exchangeSettings.Exchange != nil {
		copied := *exchangeSettings.Exchange
		copied.EnableSidecarPush = settings.Push
		exchangeSettings.Exchange = &copied
	}
	t3Settings.Exchange = exchangeSettings
	sidecarSettings := sidecart3.DefaultT3SidecarSettings()
	if t3Settings.Sidecar != nil {
		copied := *t3Settings.Sidecar
		sidecarSettings = &copied
	}
	sidecarSettings.LogTee = self.keepSidecarLogLine
	if settings.CaseClose != nil {
		settings.CaseClose.listen(sidecarSettings)
		exchangeSettings.WrapConnect = settings.CaseClose.wrapExchange
	}
	t3Settings.Sidecar = sidecarSettings
	t3, err := sidecart3.NewT3World(t, t3Settings)
	if err != nil {
		t.Fatalf("the T3 world: %v", err)
	}
	self.t3 = t3
	// before the blocks, which read their first allowance as they start
	self.AllotWrites(t, settings.WriteBudget)
	self.closes = append(self.closes, self.endWriteBudget)
	if settings.CaseClose != nil {
		settings.CaseClose.watch(t, self)
	}
	self.credentials = newE2eCredentials(t, hostsSettings, time.Now())

	// what every block shares process-wide
	self.closes = append(self.closes, mcp.Testing_SetSealSecret(self.credentials.sealSecret))
	previousMcpResource := mcp.McpResource
	mcp.McpResource = t3.Api().ServiceOrigin(WorldBlockMcp)
	self.closes = append(self.closes, func() { mcp.McpResource = previousMcpResource })
	self.closes = append(self.closes, server.Config.PushSimpleResource(evshost.BlockConfigFileName, []byte(fmt.Sprintf("# the e2e world's evs\ninstance_format: %d\n", settings.EvsInstanceFormat))))
	// urnetwork-edge's row, which api's edge client route mints the edges' clients in
	worldCreateEdgeNetwork(t.Context(), self.urnetworkEdge)
	if settings.ProSidecarLimits != nil {
		self.closes = append(self.closes, worldInstallProLimits(worldProLimits(settings)))
	}
	// api's root the dns API's, as one dns.yml gives both
	self.closes = append(self.closes, worldSetDnsUserRoot(hostsSettings.DnsRoot))

	if err := self.installInternalGate(); err != nil {
		t.Fatalf("api's internal gate: %v", err)
	}
	if err := self.startGkmReconciler(); err != nil {
		t.Fatalf("gkm's reconciler: %v", err)
	}
	// mxedge's LAN listener on a port of its own for the world's life, which smtpedge's router_lan names before mxedge
	// starts; the reservation is let go here, and each run of mxedge binds the port again
	lanPorts, releaseLanPorts, err := server.ReserveTestListenPorts("tcp")
	if err != nil {
		t.Fatalf("mxedge's LAN port: %v", err)
	}
	releaseLanPorts()
	self.mxLanAddress = netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(lanPorts[0]))
	if self.dnssec, err = newWorldDnssec(self, settings.Dnssec); err != nil {
		t.Fatalf("the DNSSEC path above the world's root: %v", err)
	}

	for _, name := range settings.Blocks {
		block, err := self.newBlock(name)
		if err != nil {
			t.Fatalf("the %s block: %v", name, err)
		}
		self.blocks = append(self.blocks, block)
	}
	for _, block := range self.blocks {
		if err := block.start(); err != nil {
			t.Fatalf("the %s block: %v", block.name, err)
		}
		// the dns edge feeds from the API, so each block is up as asked before the next starts
		if err := self.awaitStartStatus(block); err != nil {
			t.Fatal(err)
		}
	}
	return self
}

// Keeps line as name's newest. The oldest go once as many again as DumpLogLineCount stand, so a line costs no copy of
// the kept ones. Never blocks on anything but its own lock.
func (self *World) keepSidecarLogLine(name string, line string) {
	self.logLock.Lock()
	defer self.logLock.Unlock()
	if self.sidecarLogLines == nil {
		self.sidecarLogLines = map[string][]string{}
	}
	lines := append(self.sidecarLogLines[name], line)
	if count := self.settings.DumpLogLineCount; 2*count < len(lines) {
		lines = slices.Clone(lines[len(lines)-count:])
	}
	self.sidecarLogLines[name] = lines
}

// name's newest log lines, at most DumpLogLineCount, oldest first.
func (self *World) SidecarLogLines(name string) []string {
	self.logLock.Lock()
	defer self.logLock.Unlock()
	lines := self.sidecarLogLines[name]
	return slices.Clone(lines[max(0, len(lines)-self.settings.DumpLogLineCount):])
}

// The T3World under the world: its api, exchange, networks and syncs.
func (self *World) T3() *sidecart3.T3World {
	return self.t3
}

// The world's settings.
func (self *World) Settings() *WorldSettings {
	return self.settings
}

// The blocks' settings: their names, roots and waits.
func (self *World) HostsSettings() *e2eHostsSettings {
	if self.settings.Hosts != nil {
		return self.settings.Hosts
	}
	return defaultE2eHostsSettings()
}

// Fires once timeout has passed or the case's deadline has, whichever is first.
func (self *World) stepDeadline(timeout time.Duration) <-chan time.Time {
	return time.After(min(timeout, time.Until(self.caseDeadline)))
}

// A context that ends at timeout or the case's deadline, whichever is first, or with parent.
func (self *World) StepContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(timeout)
	if self.caseDeadline.Before(deadline) {
		deadline = self.caseDeadline
	}
	return context.WithDeadline(parent, deadline)
}

// Each internal gate caller's bearer, 256 random bits, and api's digests of them: the verify file api's internal gate
// surface checks callers against, served in place of api's own (T3Api.ServeInternalGate) until Close. Its routes are
// those api's main serves there (api.Routes), each on that verifier: the quota surface, the projection, the edge
// clients on the world's edge.yml and urnetwork-edge, abuse notices, identity clients, and the report key, which
// answers from controller.CurrentSmtpReportKeySource as api's does, the source the T3World's api installs over its
// gate cache and each restarted api installs again.
func (self *World) installInternalGate() error {
	self.bearers = map[server.InternalGateCaller]string{}
	verifyLines := []string{}
	for _, caller := range server.InternalGateCallers() {
		raw := make([]byte, self.settings.InternalGateBearerByteCount)
		if _, err := rand.Read(raw); err != nil {
			return err
		}
		bearer := base64.RawURLEncoding.EncodeToString(raw)
		self.bearers[caller] = bearer
		digest := sha256.Sum256([]byte(bearer))
		verifyLines = append(verifyLines, fmt.Sprintf("%s: {class: %s, sha256: [%s]}", caller, caller, hex.EncodeToString(digest[:])))
	}
	verifier, err := server.NewInternalGateVerifier([]byte(strings.Join(verifyLines, "\n") + "\n"))
	if err != nil {
		return err
	}
	urnetworkEdge := self.urnetworkEdge
	edgeConfig, err := server.ParseEdgeClientsConfig([]byte(self.edgeClientsYaml()), nil)
	if err != nil {
		return err
	}
	environment := self.settings.EdgeEnvironment
	routes := slices.Concat(
		handlers.NewQuotaServiceHandlers(nil, &handlers.QuotaServiceDeps{Verifier: verifier}).Routes(),
		handlers.NewInternalGateProjectionHandlers(&handlers.InternalGateProjectionDeps{Verifier: verifier}).Routes(),
		handlers.NewInternalGateEdgeClientHandlers(&handlers.InternalGateEdgeClientDeps{
			Verifier:    verifier,
			Config:      func() (*server.EdgeClientsConfig, error) { return edgeConfig, nil },
			EdgeNetwork: func() (server.Id, bool) { return urnetworkEdge, true },
			Environment: func() (string, error) { return environment, nil },
		}).Routes(),
		handlers.NewInternalGateAbuseNoticeHandlers(&handlers.InternalGateAbuseNoticeDeps{Verifier: verifier}).Routes(),
		handlers.NewInternalGateIdentityClientsHandlers(&handlers.InternalGateIdentityClientsDeps{Verifier: verifier}).Routes(),
		handlers.NewInternalGateReportKeyHandlers(&handlers.InternalGateReportKeyDeps{Verifier: verifier}).Routes(),
	)
	self.t3.Api().ServeInternalGate(router.NewRouter(self.t3.Context(), routes))
	self.closes = append(self.closes, func() { self.t3.Api().ServeInternalGate(nil) })
	return nil
}

// edge.yml as api reads it for the world: the exchange's url, and each edge block's K clients on the world's one edge
// host.
func (self *World) edgeClientsYaml() string {
	hostsSettings := self.HostsSettings()
	host := self.settings.EdgeHost
	lines := []string{
		"platform_url: " + self.t3.Exchange().PlatformUrl(),
		"blocks:",
		fmt.Sprintf("  tlsedge: {clients: %d, hosts: [%s]}", worldTlsEdgeSettings(hostsSettings).Clients, host),
		fmt.Sprintf("  smtpedge: {clients: %d, hosts: [%s]}", sidecar.DefaultEdgeClientPoolSettings().ClientCount, host),
		fmt.Sprintf("  mxedge: {clients: %d, hosts: [%s]}", e2eMxEdgeSettings(hostsSettings).MxEdge.Clients, host),
	}
	return strings.Join(lines, "\n") + "\n"
}

// The bearer caller sends to api's internal gate.
func (self *World) bearer(caller server.InternalGateCaller) string {
	return self.bearers[caller]
}

// A client of api's internal gate as a block's is: T3Api's transport, so the request reaches api in process at its
// origin, never following a redirect off it.
func (self *World) apiClient() *http.Client {
	return &http.Client{
		Transport: self.t3.Api().Transport(),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// The origin api serves at.
func (self *World) apiOrigin() string {
	return self.t3.Api().Settings().ApiOrigin
}

// The block named name, nil for one the world does not run.
func (self *World) Block(name string) *worldBlock {
	for _, block := range self.blocks {
		if block.name == name {
			return block
		}
	}
	return nil
}

// Waits until block's /status answers as StartStatus asks.
func (self *World) awaitStartStatus(block *worldBlock) error {
	switch self.settings.StartStatus[block.name] {
	case worldStatusUp:
		_, err := block.AwaitStatus("up", e2eStatusAnswers)
		return err
	default:
		_, err := block.AwaitStatus("ok", e2eStatusReady)
		return err
	}
}

// Ends the world: its blocks, newest first, then what it installed, then the T3World with its networks and stores.
// Safe to call again.
func (self *World) Close() {
	var closes []func()
	closed := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.closed {
			return false
		}
		self.closed = true
		closes = self.closes
		self.closes = nil
		return true
	}()
	if !closed {
		return
	}
	// the sidecars first, so no block drains under a client's retries
	if self.t3 != nil {
		self.t3.CloseNetworks()
	}
	for index := len(self.blocks) - 1; 0 <= index; index -= 1 {
		if err := self.blocks[index].stop(); err != nil {
			self.t.Errorf("%v", err)
		}
	}
	for index := len(closes) - 1; 0 <= index; index -= 1 {
		closes[index]()
	}
	if self.t3 != nil {
		self.t3.Close()
	}
	self.lbTransport.CloseIdleConnections()
	self.statusClient.CloseIdleConnections()
}

// One block of the world: how to run it, and its current run, which chaos stops and starts again on the same stores.
type worldBlock struct {
	world *World
	name  string
	// the origin the lb serves it at (T3Api.ServeService), "" for a block no client reaches over http
	service string
	// the service ports it takes direct connections on, each on a listener of its own, and whether its DNS port takes
	// UDP too
	directPorts []int
	directUdp   bool
	// the loopback address a direct port binds where another block's config names it, every run on the same one; any
	// other binds a port the OS picks
	fixedAddresses map[int]netip.AddrPort
	// one run of the block until ctx ends, on its listeners, which it takes
	run func(ctx context.Context, listeners *worldBlockListeners) error

	stateLock sync.Mutex
	current   *worldBlockRun
	// how many runs have started
	runCount int
	// the requests its lb answered 503 because no run was there to serve them
	refusalCount atomic.Int64
}

// The listeners one run of a block is given, each on a port the OS picked.
type worldBlockListeners struct {
	status net.Listener
	// by service port
	direct map[int]net.Listener
	udp    net.PacketConn
}

// One run of a block.
type worldBlockRun struct {
	statusAddress   string
	directAddresses map[int]string
	udpAddress      string
	cancel          context.CancelFunc
	// closed once Run has returned, err then holding what it returned
	done chan struct{}
	err  error
}

// The block's name.
func (self *worldBlock) Name() string {
	return self.name
}

// How many runs of the block have started: 1 until chaos restarts it.
func (self *worldBlock) RunCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.runCount
}

// How many requests the lb answered 503 while the block was stopped.
func (self *worldBlock) RefusalCount() int64 {
	return self.refusalCount.Load()
}

// The current run, nil while the block is stopped.
func (self *worldBlock) currentRun() *worldBlockRun {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.current
}

// The address the current run takes port's direct connections on, "" while the block is stopped.
func (self *worldBlock) DirectAddress(port int) string {
	if run := self.currentRun(); run != nil {
		return run.directAddresses[port]
	}
	return ""
}

// The address the current run takes DNS over UDP on, "" while the block is stopped.
func (self *worldBlock) UdpAddress() string {
	if run := self.currentRun(); run != nil {
		return run.udpAddress
	}
	return ""
}

// Starts a run on fresh listeners, its origin served through the world's lb from the first run on.
func (self *worldBlock) start() error {
	listeners := &worldBlockListeners{direct: map[int]net.Listener{}}
	closeListeners := func() {
		if listeners.status != nil {
			listeners.status.Close()
		}
		for _, listener := range listeners.direct {
			listener.Close()
		}
		if listeners.udp != nil {
			listeners.udp.Close()
		}
	}
	var err error
	if listeners.status, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		return err
	}
	run := &worldBlockRun{
		statusAddress:   listeners.status.Addr().String(),
		directAddresses: map[int]string{},
		done:            make(chan struct{}),
	}
	for _, port := range self.directPorts {
		address := "127.0.0.1:0"
		if fixed, ok := self.fixedAddresses[port]; ok {
			address = fixed.String()
		}
		listener, err := net.Listen("tcp", address)
		if err != nil {
			closeListeners()
			return err
		}
		listeners.direct[port] = listener
		run.directAddresses[port] = listener.Addr().String()
	}
	if self.directUdp {
		if listeners.udp, err = net.ListenPacket("udp", "127.0.0.1:0"); err != nil {
			closeListeners()
			return err
		}
		run.udpAddress = listeners.udp.LocalAddr().String()
	}
	started := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.current != nil {
			return false
		}
		self.current = run
		self.runCount += 1
		return true
	}()
	if !started {
		closeListeners()
		return fmt.Errorf("%s runs already", self.name)
	}
	ctx, cancel := context.WithCancel(context.Background())
	run.cancel = cancel
	go func() {
		defer close(run.done)
		run.err = self.run(ctx, listeners)
	}()
	if self.service != "" && self.RunCount() == 1 {
		if err := self.world.t3.Api().ServeService(self.service, &worldLb{block: self}); err != nil {
			self.stop()
			return err
		}
	}
	return nil
}

// Ends the current run, the block's SIGTERM, and waits for its Run to drain, close and return nil. Nothing while the
// block is stopped.
func (self *worldBlock) stop() error {
	run := func() *worldBlockRun {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		run := self.current
		self.current = nil
		return run
	}()
	if run == nil {
		return nil
	}
	run.cancel()
	select {
	case <-run.done:
		if run.err != nil {
			return fmt.Errorf("%s's Run returned %v", self.name, run.err)
		}
		return nil
	case <-time.After(self.world.settings.StopTimeout):
		return fmt.Errorf("%s's Run did not return within %s of its end", self.name, self.world.settings.StopTimeout)
	}
}

// GET /status's status on the current run, false when it answers none or the block is stopped.
func (self *worldBlock) Status() (string, bool) {
	run := self.currentRun()
	if run == nil {
		return "", false
	}
	response, err := self.world.statusClient.Get("http://" + run.statusAddress + "/status")
	if err != nil {
		return "", false
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", false
	}
	result := &router.WarpStatusResult{}
	if err := decodeJson(response.Body, result); err != nil {
		return "", false
	}
	return result.Status, true
}

// Waits until the current run's /status answers a status want takes, and returns it; an error with the last status
// past the hosts' StatusTimeout or the case's deadline, or once the run ended. /status is the block's own latch, with
// no hook to wait on, so it is asked every StatusPollInterval.
func (self *worldBlock) AwaitStatus(what string, want func(status string) bool) (string, error) {
	settings := self.world.HostsSettings()
	deadline := self.world.stepDeadline(settings.StatusTimeout)
	last := "no answer"
	for {
		run := self.currentRun()
		if run == nil {
			return "", fmt.Errorf("%s is stopped, so its /status is never %s", self.name, what)
		}
		if status, ok := self.Status(); ok {
			if want(status) {
				return status, nil
			}
			last = status
		}
		select {
		case <-run.done:
			return "", fmt.Errorf("%s ended before its /status was %s: %v", self.name, what, run.err)
		case <-deadline:
			return "", fmt.Errorf("%s's /status was never %s within its step's or the case's bound; last %q", self.name, what, last)
		case <-time.After(settings.StatusPollInterval):
		}
	}
}

// The chaos hook: stops the named block mid-run, as a crash or a deploy's SIGTERM does, and starts it again on the same
// stores and new listeners, then waits until it answers as the world's start asked. Its origin answers 503 between the
// two, as the lb does with no upstream, and a client's retries carry it over.
func (self *World) Restart(name string) error {
	block := self.Block(name)
	if block == nil {
		return fmt.Errorf("the world runs no %s", name)
	}
	if err := block.stop(); err != nil {
		return err
	}
	if err := block.start(); err != nil {
		return err
	}
	return self.awaitStartStatus(block)
}

// Stops the named block until Start: chaos's first half, for a scenario that acts while it is down.
func (self *World) Stop(name string) error {
	block := self.Block(name)
	if block == nil {
		return fmt.Errorf("the world runs no %s", name)
	}
	return block.stop()
}

// Takes every device's route to the named block, which runs on, until back gives it back and answers how many requests
// found none. A device that hears nothing is offline, and its person's sessions go on. Stop's 503 is an answer, at which
// they stop (DESIGN-COMPUTE 7.10, owner decision 1142).
func (self *World) CutRoute(name string) (back func() int, err error) {
	block := self.Block(name)
	if block == nil {
		return nil, fmt.Errorf("the world runs no %s", name)
	}
	cut, err := self.T3().Api().AddFault(sidecart3.T3ApiFault{Service: block.service, Unreachable: true})
	if err != nil {
		return nil, err
	}
	return cut.Stop, nil
}

// Starts the named block again after Stop, on the same stores and new listeners, and waits until it answers as the
// world's start asked.
func (self *World) Start(name string) error {
	block := self.Block(name)
	if block == nil {
		return fmt.Errorf("the world runs no %s", name)
	}
	if err := block.start(); err != nil {
		return err
	}
	return self.awaitStartStatus(block)
}

// The lb in front of one block's routes, as warp's nginx is: each request to the block's origin goes over loopback
// http to the block's current run, its host the origin's, X-UR-Forwarded-For the address the request came from and the
// forwarding headers a client could send cleared (router/ingress.go's contract), its answer streamed back. 503 while
// the block is stopped.
type worldLb struct {
	block *worldBlock
}

func (self *worldLb) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if caseClose := self.block.world.settings.CaseClose; caseClose != nil {
		caseClose.wrap(self.block.name, http.HandlerFunc(self.serve)).ServeHTTP(w, r)
		return
	}
	self.serve(w, r)
}

func (self *worldLb) serve(w http.ResponseWriter, r *http.Request) {
	run := self.block.currentRun()
	if run == nil {
		self.block.refusalCount.Add(1)
		http.Error(w, "no upstream", http.StatusServiceUnavailable)
		return
	}
	target := &url.URL{Scheme: "http", Host: run.statusAddress}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(proxyRequest *httputil.ProxyRequest) {
			proxyRequest.SetURL(target)
			proxyRequest.Out.Host = proxyRequest.In.Host
			proxyRequest.Out.Header.Del("X-Forwarded-For")
			proxyRequest.Out.Header.Del("X-Forwarded-Source-Port")
			proxyRequest.Out.Header.Del("X-UR-Request-Buffering")
			proxyRequest.Out.Header.Set("X-UR-Forwarded-For", proxyRequest.In.RemoteAddr)
		},
		Transport:     self.block.world.lbTransport,
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, "upstream failed", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}

var errWorldClosed = errors.New("the world has closed")
