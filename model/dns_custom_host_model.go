package model

// §12.8's custom domains (DNS-M6-02, DNS-M7-03; R-DNS-3, D-DNS-9, I-8, R-CTX-20; DESIGN-DETAILS 17.7):
// network_dns_custom_host's rows and the routes that make and remove them on every plan (D-TIER-26).
//
//   - A custom host is <host>.<domain>, or an apex <domain>, of one of the network's verified domains
//     (§7.6), mapped to a host owner of the network's zone, <host>.<label>.<root>: never the zone's apex,
//     an alias's or a scope's, whose CAA would govern the zone's device certificates (RFC 8659 §3), and
//     never * or a system owner.
//   - Strong mode is the default and every apex's: the row commits pending, unmapped, with
//     effective_caa_chain_ok false, and only certs' CAA walk and probe make it active, through
//     DnsCustomHostResultInTx (TLS-M6-04). Weak mode, a CNAME into the root, is active at once and taken
//     only with §2.8 EX1's disclosure accepted in the request, which an admin event records.
//   - DnsCustomHostResultInTx takes certs' verdict. A pending host passing goes active; one failing, a walk
//     that met a URnetwork zone or a failed probe, is refused, its row removed, with
//     custom_host_caa_operator_alias in an admin event. On §13.8's later schedule a failure clears
//     effective_caa_chain_ok and records EX1's exception in an admin event that alarms the network's Owners
//     and Admins through the network authority notice, the host staying mapped; a pass sets it again.
//   - DnsCustomHostActiveRows is the map's source: the active TLS hosts, which tlsedge routes by SNI to
//     tls/<port>/<owner> (TLS-M6-02) and DNS-M6-03 versions for each lb interface.
//   - A third state, withheld (QD-840), is a web host a downgrade took out of the map and tlsedge's routing
//     after §20.7's 14 days (dns_withhold_model.go): its row, CAA mode and chain check stay for a renewal's
//     release, which sets it active at the next map version with no new walk. Every reader of the active rows
//     leaves it out, certs judges it neither way (ErrDnsCustomHostWithheld), and it still counts toward its
//     owner's limit, so a release never takes an owner past it.
//   - A strict-mode MX host (§15.4, owner decision 98; DNS-M7-03) is a row whose owner is the network's
//     mail host, mx.<label>.<root>: the customer's own <mx>.<domain>, with its MX, TLSA and addresses in
//     its own signed zone, mapped here for mxedge (§2.8 mx-3). dns publishes nothing for it, since only
//     that path carries strict mode's claim; it is active at once, never in the TLS map, and
//     DnsStrictMxHostRows lists it. Mapping one also moves the envelope of mail sent From each verified
//     domain it stands at or under to b.<domain>, whether or not mail.strict is signed yet, and removing it
//     moves the envelope back (QD-1129; GetSmtpStrictCustomDomains, which the gate and GET /mail/status read).
//   - Each custom host consumes one dns_entries unit and one tls_endpoints unit, which pays for the
//     owner's own port-443 endpoint too: Community has one unit, and serves a custom host with it
//     (CO-130). A second host on the owner takes another. A network maps at
//     most SocketsSettings.CertifiedNameMaxCount custom hosts to one owner, since a listener lists every
//     custom host of its owner it is certified for (DESIGN-DETAILS 17.2.10).
//   - Each removal, the route's and a domain's (DnsRemoveDomainCustomHostsInTx, which the domain's removal
//     and its daily drop call), is one transaction a model function can join, where TLS-M6-05 adds 17.2.12's
//     move of the host's certificate rows.
//
// The map's versions, readiness and map-stale are DNS-M6-03's (dns_custom_host_map_model.go): each change to
// the active rows here raises the map's version in its transaction, and a row's map_version and ready_time are
// written there. Nothing here runs unless the binary links MG2, MG5 and MG6.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/socketsservice"

	"github.com/urnetwork/server"
)

// The admin events of custom hosts (§7.11): the network is the target, and no host is said (I-13).
const (
	AdminEventActionDnsCustomHostAdd    = "dns.custom_host_add"
	AdminEventActionDnsCustomHostRemove = "dns.custom_host_remove"
	// certs' verdict on a host's CAA (§12.8 step 3)
	AdminEventActionDnsCustomHostCaa = "dns.custom_host_caa"
	AdminEventTargetDnsCustomHost    = "dns_custom_host"
)

// The results a custom host's events carry beside ok.
const (
	// a weak-mode host, with §2.8 EX1's exception disclosed and accepted
	AdminEventResultDnsCustomHostWeak = "weak_mode"
	// a pending host's walk met a URnetwork zone, or its probe failed: refused (§12.8 step 3)
	AdminEventResultDnsCustomHostOperatorAlias = "custom_host_caa_operator_alias"
	// an active host's later check failed: exposed as a weak-mode host is (§2.8 EX1)
	AdminEventResultDnsCustomHostExposed = "custom_host_caa_exposed"
)

// The network authority notice's word for a custom host's CAA exception: a URnetwork account could be
// admitted to issue for it.
const SecurityNetworkAuthorityCustomHostCaa = "custom_host_caa"

var (
	// The host is no custom host of the network.
	ErrDnsCustomHostUnknown = errors.New("dns custom host unknown")
	// A downgrade withholds the host (QD-840), so certs' verdict waits for a release: the error wraps
	// ErrDnsCustomHostUnknown too, as for any host certs does not judge, and tells certs the row stands.
	ErrDnsCustomHostWithheld = errors.New("dns custom host withheld")
)

// Whether the binary links what custom hosts read.
func dnsCustomHostLinked() bool {
	return server.SidecarMg2Linked() && server.SidecarMg5Linked() && server.SidecarMg6Linked()
}

// The separate direct MX feature still requires Team. Custom host mapping has no tier gate.
var dnsRequireTeamTierInTx = RequireTeamTierInTx

// The most custom hosts one owner maps from: SocketsSettings.CertifiedNameMaxCount.
func dnsCustomHostOwnerMaxCount() int {
	return socketsservice.DefaultSocketsSettings().CertifiedNameMaxCount
}

// One row of network_dns_custom_host.
type DnsCustomHostRow struct {
	// lowercase, no final dot
	Host string
	// the root, canonical
	Root      string
	NetworkId server.Id
	// the host owner, canonical
	Owner               string
	State               string
	CaaMode             string
	EffectiveCaaChainOk bool
	MapVersion          uint64
	ReadyTime           *time.Time
	CreateTime          time.Time
}

// Whether the row is a strict-mode MX host: its owner is the network's mail host.
func (self *DnsCustomHostRow) StrictMx() bool {
	return strings.HasPrefix(self.Owner, dnsMailHostLabel+".")
}

// The row as GET /network/dns and the routes show it.
func (self *DnsCustomHostRow) answer() *sidecar.DnsCustomHost {
	return &sidecar.DnsCustomHost{
		Host:                self.Host,
		Owner:               self.Owner,
		State:               self.State,
		CaaMode:             self.CaaMode,
		EffectiveCaaChainOk: self.EffectiveCaaChainOk,
		Ready:               self.ReadyTime != nil,
	}
}

const dnsCustomHostColumns = `host, root, network_id, owner, state, caa_mode, effective_caa_chain_ok, map_version, ready_time, create_time`

func scanDnsCustomHostRow(result server.PgResult) *DnsCustomHostRow {
	row := &DnsCustomHostRow{}
	var mapVersion int64
	server.Raise(result.Scan(
		&row.Host,
		&row.Root,
		&row.NetworkId,
		&row.Owner,
		&row.State,
		&row.CaaMode,
		&row.EffectiveCaaChainOk,
		&mapVersion,
		&row.ReadyTime,
		&row.CreateTime,
	))
	row.MapVersion = dnsSerialFromColumn(mapVersion)
	return row
}

// The rows a query's where clause selects, in host order.
func getDnsCustomHostRowsInTx(ctx context.Context, query server.PgCanQuery, where string, args ...any) []*DnsCustomHostRow {
	rows := []*DnsCustomHostRow{}
	result, err := query.Query(ctx, `SELECT `+dnsCustomHostColumns+` FROM network_dns_custom_host WHERE `+where+` ORDER BY host`, args...)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			rows = append(rows, scanDnsCustomHostRow(result))
		}
	})
	return rows
}

// The network's custom hosts, strict-mode MX hosts included, in host order.
func getNetworkDnsCustomHostsInTx(ctx context.Context, query server.PgCanQuery, networkId server.Id) []*DnsCustomHostRow {
	return getDnsCustomHostRowsInTx(ctx, query, `network_id = $1`, networkId)
}

// Every active custom host for the TLS edge, strict-mode MX hosts left out, in host order: the map's
// source (§13.4; TLS-M6-02, DNS-M6-03). Empty in a binary that does not link MG6.
func DnsCustomHostActiveRows(ctx context.Context) []*DnsCustomHostRow {
	rows := []*DnsCustomHostRow{}
	if !dnsCustomHostLinked() {
		return rows
	}
	server.Db(ctx, func(conn server.PgConn) {
		rows = DnsCustomHostActiveRowsInTx(ctx, conn)
	})
	return rows
}

// DnsCustomHostActiveRows in the caller's transaction.
func DnsCustomHostActiveRowsInTx(ctx context.Context, query server.PgCanQuery) []*DnsCustomHostRow {
	rows := []*DnsCustomHostRow{}
	for _, row := range getDnsCustomHostRowsInTx(ctx, query, `state = $1`, sidecar.DnsCustomHostStateActive) {
		if !row.StrictMx() {
			rows = append(rows, row)
		}
	}
	return rows
}

// The network's strict-mode MX hosts, which mxedge maps by SNI to the network (§12.8 step 4, §2.8 mx-3),
// in host order. Empty in a binary that does not link MG6.
func DnsStrictMxHostRows(ctx context.Context, networkId server.Id) []*DnsCustomHostRow {
	rows := []*DnsCustomHostRow{}
	if !dnsCustomHostLinked() {
		return rows
	}
	server.Db(ctx, func(conn server.PgConn) {
		for _, row := range getNetworkDnsCustomHostsInTx(ctx, conn, networkId) {
			if row.StrictMx() {
				rows = append(rows, row)
			}
		}
	})
	return rows
}

// One add or remove as a route takes it.
type DnsCustomHostRequest struct {
	Root      string
	NetworkId server.Id
	Add       *sidecar.DnsCustomHostAddRequest
	Remove    *sidecar.DnsCustomHostRemoveRequest
	// The admin event's actor (§7.11).
	ActorKind string
	ActorId   *server.Id
	RequestId *server.Id
}

// The verified domain of the network that host is, or is under, the longest one, "" for none.
func getNetworkDnsCustomHostDomainInTx(ctx context.Context, query server.PgCanQuery, networkId server.Id, host string) string {
	domain := ""
	result, err := query.Query(
		ctx,
		`
			SELECT domain FROM network_domain
			WHERE network_id = $1 AND verify_time IS NOT NULL AND ($2 = domain OR $2 LIKE '%.' || domain)
			ORDER BY length(domain) DESC
			LIMIT 1
		`,
		networkId,
		host,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&domain))
		}
	})
	return domain
}

// The host label of owner, <host>.<label>.<root>, if owner is a host owner of the label's zone a custom host
// may map to: one lowercase LDH label below the apex, not *, not an underscore label, not a word-number
// label, which burners keep, and not b, mail or mta-sts, §12.7's system hosts. mx is the network's mail
// host, which only a strict-mode MX host maps to.
func dnsCustomHostOwnerLabel(owner string, apex string) (string, error) {
	rest, ok := strings.CutSuffix(owner, "."+apex)
	if !ok || rest == "" || strings.Contains(rest, ".") {
		return "", fmt.Errorf("the owner %s is no host of the zone %s", owner, apex)
	}
	if sidecar.ProgramShareLabelReserved(rest) {
		return "", fmt.Errorf("the program share namespace is reserved")
	}
	if !isDnsCtLabel(rest) || sidecar.IsWordNumberDnsLabel(rest) {
		return "", fmt.Errorf("the owner %s is no host a custom host maps to", owner)
	}
	switch rest {
	case dnsMailEnvelopeLabel, "mail", "mta-sts":
		return "", fmt.Errorf("%s is a system owner", rest)
	}
	return rest, nil
}

// §12.8's custom-host-add (see the file header): the host as it stands, or a *sidecar.DnsApiError with
// nothing written. Adding a host the network already maps to the same owner in the same mode answers it
// again.
func AddDnsCustomHost(ctx context.Context, request *DnsCustomHostRequest) (*sidecar.DnsCustomHostAnswer, error) {
	if !dnsCustomHostLinked() {
		return nil, dnsRecordsUnavailable("the custom-host tables are not linked")
	}
	if request == nil || request.NetworkId == (server.Id{}) || request.Add == nil {
		return nil, dnsRecordsInvalid("no body")
	}
	root := dnsLabelRoot(request.Root)
	add := request.Add
	host, err := NormalizeNetworkDomain(add.Host)
	if err != nil {
		return nil, dnsRecordsInvalid("%v", err)
	}
	if sidecar.ProgramShareLabelReserved(host) {
		return nil, dnsRecordsInvalid("the program share namespace is reserved")
	}
	trimmedRoot := strings.TrimSuffix(root, ".")
	if host == trimmedRoot || strings.HasSuffix(host, "."+trimmedRoot) {
		return nil, dnsRecordsInvalid("%s is under the root, where no custom host is", host)
	}
	mode := add.Mode
	if mode == "" {
		mode = sidecar.DnsCustomHostModeStrong
	}
	if mode != sidecar.DnsCustomHostModeStrong && mode != sidecar.DnsCustomHostModeWeak {
		return nil, dnsRecordsInvalid("mode %q is neither strong nor weak", add.Mode)
	}
	if mode == sidecar.DnsCustomHostModeWeak && !add.WeakDisclosureAccepted {
		return nil, dnsRecordsInvalid("weak mode is taken only with its disclosure accepted (§2.8 EX1)")
	}
	owner := sidecar.CanonicalDnsRecordName(add.Owner)
	var answer *sidecar.DnsCustomHostAnswer
	var returnErr error
	err = dnsCatchRefusal(func() {
		// These readers use their own stores. Keep all their work outside the transaction.
		facts := readDnsCustomHostFacts(ctx, request.NetworkId, owner)
		server.Tx(ctx, func(tx server.PgTx) {
			answer, returnErr = addDnsCustomHostInTx(ctx, tx, root, host, owner, mode, request, facts)
			if returnErr != nil {
				panic(dnsWriteRefusal{err: returnErr})
			}
		}, server.TxReadCommitted)
	})
	if err != nil {
		return nil, dnsRecordsApiError(err)
	}
	if (&DnsCustomHostRow{Owner: owner}).StrictMx() && mailRouteLinked() {
		// the routers take mail for the host from here on
		if _, err := ProjectMailRoutes(ctx, request.NetworkId, root); err != nil {
			// the pass writes it within its round
			glog.Warningf("[mail]the route of a custom MX host mapped just now waits for the pass: %v\n", err)
		}
	}
	return answer, nil
}

// Read endpoint and scope facts before taking the transaction's locks. owners are the ones about to be mapped, whose
// published endpoints the new host's unit pays for.
func readDnsCustomHostFacts(ctx context.Context, networkId server.Id, owners ...string) *dnsCustomHostFacts {
	facts := &dnsCustomHostFacts{standing: proSidecarLimitNone}
	facts.scopes, _ = dnsNetworkScopeLabels(ctx, networkId)
	if Pro().EnforceSidecarLimits {
		facts.standing, _, facts.err = networkTlsEndpointsLimit(ctx, networkId, proSidecarLimitNone)
		if facts.err == nil {
			facts.published, facts.err = dnsPublishedEndpointCount(ctx, networkId, server.NowUtc(), owners...)
		}
	}
	return facts
}

// Read once per add. The row and replay checks run before a failed read refuses a new mapping.
type dnsCustomHostFacts struct {
	strictPolicy bool
	scopes       []string
	published    int64
	standing     int64
	err          error
}

// The worker installs its gate projection. The API reads its own verified tip and the socket store's listing.
func dnsApiPublishedNames(ctx context.Context, networkId server.Id, now time.Time) ([]*TlsPublishedName, error) {
	sequencer, err := CurrentConfigLogSequencer()
	if err != nil {
		return nil, err
	}
	state, err := sequencer.CaughtUpState(ctx, networkId)
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, ErrTlsPublishedNamesUnavailable
	}
	published, err := dnsEdgePublishedOfState(state, now)
	if err != nil {
		return nil, err
	}
	return TlsPublishedNamesOf(ctx, networkId, published.Names), nil
}

// The API's live Community registrations, including devices with no hosted configuration log.
func dnsApiLiveNames(ctx context.Context, networkId server.Id) ([]string, error) {
	return NewSocketStore(nil, nil).LiveTlsNames(ctx, connect.Id(networkId))
}

// The network's published (host, port) pairs. Each may appear once per served name, but counts once here.
// Custom mappings are charged separately and pay for the endpoint they map to, as those about to map to owners do, and
// the system's mta-sts service has no quota cost.
func dnsPublishedEndpointCount(ctx context.Context, networkId server.Id, now time.Time, owners ...string) (int64, error) {
	network := &tlsPublishedNamesNetwork{networkId: networkId, head: networkHasAclDocument(ctx, networkId)}
	source := TlsPublishedNamesSource(dnsApiPublishedNames)
	if installed := tlsPublishedNamesSource.Load(); installed != nil {
		source = *installed
	}
	live := TlsLiveNamesSource(dnsApiLiveNames)
	if installed := tlsLiveNamesSource.Load(); installed != nil {
		live = *installed
	}
	settings := GetNetworkLogLocalSettings()
	if settings.Unknown {
		// a count without a Community network's names would let it take more than its own
		return 0, ErrTlsPublishedNamesUnavailable
	}
	// Only abuse scanning adds program-page leases to a hosted projection.
	names, err := tlsPublishedNamesOfNetwork(ctx, source, &live, network, now, settings.CommunityLocal, false)
	if err != nil {
		return 0, err
	}
	type endpoint struct {
		host string
		port int
	}
	endpoints := map[endpoint]bool{}
	for _, name := range names {
		if name != nil && (name.ExpireTime.IsZero() || now.Before(name.ExpireTime)) && !(name.Host == tlsDowngradeSystemHost && name.Port == tlsDowngradeSystemPort) {
			endpoints[endpoint{host: name.Host, port: name.Port}] = true
		}
	}
	paidHosts := dnsCustomHostOwnerHosts(ctx, networkId)
	for _, owner := range owners {
		paidHosts = append(paidHosts, dnsCustomHostOwnerHost(owner))
	}
	for _, host := range paidHosts {
		delete(endpoints, endpoint{host: host, port: dnsCustomHostPort})
	}
	return int64(len(endpoints)), nil
}

// The port a custom host is served on, the owner's there.
const dnsCustomHostPort = 443

// The host of the network's zone an owner names: its first label.
func dnsCustomHostOwnerHost(owner string) string {
	host, _, _ := strings.Cut(owner, ".")
	return host
}

// The hosts of the network's zone its custom web hosts map to, in name order, a pending or withheld one's included as
// its unit is (dnsCustomHostCount). A strict-mode MX host's owner serves no TLS name.
func dnsCustomHostOwnerHosts(ctx context.Context, networkId server.Id) []string {
	hosts := []string{}
	if !dnsCustomHostLinked() {
		return hosts
	}
	server.Db(ctx, func(conn server.PgConn) {
		for _, row := range getNetworkDnsCustomHostsInTx(ctx, conn, networkId) {
			if !row.StrictMx() {
				hosts = append(hosts, dnsCustomHostOwnerHost(row.Owner))
			}
		}
	})
	slices.Sort(hosts)
	return slices.Compact(hosts)
}

// Pending and withheld hosts retain their rows and count until removed. Active listeners and grants can use
// only the remaining units.
func dnsCustomHostCount(ctx context.Context, networkId server.Id) (count int64) {
	if dnsCustomHostLinked() {
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM network_dns_custom_host WHERE network_id = $1`, networkId).Scan(&count))
		})
	}
	return
}

// Allocate an owner and reserve capacity in both quotas. A replay of the same mapping consumes nothing.
func addDnsCustomHostInTx(ctx context.Context, tx server.PgTx, root string, host string, owner string, mode string, request *DnsCustomHostRequest, facts *dnsCustomHostFacts) (*sidecar.DnsCustomHostAnswer, error) {
	networkId := request.NetworkId
	policyHost := strings.HasPrefix(host, mailPolicyLabel+".")
	if policyHost {
		if !server.SidecarMailPolicyLinked() {
			return nil, dnsRecordsRefused("the mail policy host is reserved")
		}
		domain := mailPolicyDomain(host)
		if domain == "" {
			return nil, dnsRecordsInvalid("invalid mail policy domain")
		}
		// Lock the original authority before the label, zone and map.
		current := getNetworkDomainWithQuery(ctx, tx, networkId, domain, true)
		if current == nil || current.VerifyTime == nil {
			return nil, dnsRecordsRefused("no verified mail policy domain")
		}
	}
	// Serialize with RRset writers before taking the label lock.
	server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('dns_records:' || $1::uuid::text, 0))`, networkId))
	label, err := EnsureNetworkLabelInTx(ctx, tx, networkId, root)
	if err != nil {
		return nil, err
	}
	apex := label + "." + root
	hostLabel, err := dnsCustomHostOwnerLabel(owner, apex)
	var snapshot *mailDnsSnapshot
	if policyHost && owner == mailPolicyLabel+"."+apex {
		lockDnsZoneInTx(ctx, tx, root, networkId)
		snapshot = mailPolicyZone(ctx, tx, networkId, root, server.NowUtc())
		if snapshot == nil || snapshot.apex != apex {
			return nil, dnsRecordsRefused("the mail policy is unavailable")
		}
		hostLabel, err = mailPolicyLabel, nil
	} else if policyHost {
		return nil, dnsRecordsRefused("the mail policy host is reserved")
	}
	if err != nil {
		return nil, dnsRecordsInvalid("%v", err)
	}
	// a Team scope's @ is no host owner: its CAA would govern the scope's device certificates (DNS-M6-06)
	if slices.Contains(facts.scopes, hostLabel) ||
		dnsScopeWritten(owner, getDnsZoneRowsInTx(ctx, tx, root, networkId)) {
		return nil, dnsRecordsInvalid("the owner %s is a Team scope's apex", owner)
	}
	strictMx := hostLabel == dnsMailHostLabel
	domain := getNetworkDnsCustomHostDomainInTx(ctx, tx, networkId, host)
	if domain == "" {
		return nil, dnsRecordsRefused("%s is under no verified domain of the network (§7.6)", host)
	}
	if mode == sidecar.DnsCustomHostModeWeak && (host == domain || strictMx) {
		return nil, dnsRecordsInvalid("weak mode is a CNAME, which no apex and no mail host takes")
	}
	// the network's custom hosts change one at a time, so the owner's count holds
	lockDnsCustomHostInTx(ctx, tx, networkId)
	var policyMx []string
	if policyHost {
		if host != mailPolicyLabel+"."+domain {
			return nil, dnsRecordsRefused("the mail policy requires the exact verified domain")
		}
		var allowed bool
		policyMx, allowed = snapshot.approvedPolicy(domain, mode, request.Add, facts.strictPolicy, getNetworkDnsCustomHostsInTx(ctx, tx, networkId))
		if !allowed {
			return nil, dnsRecordsRefused("the mail policy mode or disclosure is missing")
		}
		var delegated bool
		server.Raise(tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM network_domain WHERE network_id=$1 AND domain=$2 AND verify_time IS NOT NULL AND acme_token IS NOT NULL)`, networkId, domain).Scan(&delegated))
		if !delegated {
			return nil, dnsRecordsRefused("the mail policy challenge target is missing")
		}
	}
	if existing := getDnsCustomHostRowsInTx(ctx, tx, `host = $1`, host); 0 < len(existing) {
		row := existing[0]
		if row.NetworkId == networkId && row.Owner == owner && row.CaaMode == mode {
			if policyHost {
				binding := getMailPolicyBinding(ctx, tx, row)
				if binding == nil || !binding.verified || binding.departed != nil || !slices.Equal(binding.mx, policyMx) {
					return nil, dnsRecordsRefused("the mail policy binding is stale")
				}
			}
			answer := &sidecar.DnsCustomHostAnswer{CustomHost: row.answer()}
			if policyHost && mode == sidecar.DnsCustomHostModeWeak {
				answer.Disclosure = sidecar.DnsCustomHostWeakDisclosure
			}
			return answer, nil
		}
		return nil, dnsRecordsError(http.StatusConflict, sidecar.DnsApiCodeRefused, "%s is mapped already; remove it first", host)
	}
	_, limits := currentDnsRecordsDeps()
	for _, key := range []string{DnsEntriesLimitKey, sidecar.AclTlsEndpointsLimitKey} {
		limit, enforced := limits.LimitInTx(ctx, tx, networkId, key)
		if !enforced {
			continue
		}
		standingBinds := false
		if key == sidecar.AclTlsEndpointsLimitKey {
			if facts.err != nil {
				return nil, dnsRecordsUnavailable("the network's TLS endpoint usage or standing is unavailable")
			}
			if facts.standing >= 0 && (limit < 0 || facts.standing <= limit) {
				limit, standingBinds = facts.standing, true
			}
		}
		if limit == proSidecarLimitNone {
			continue
		}
		var used int64
		if key == DnsEntriesLimitKey {
			used = DnsEntryCountInTx(ctx, tx, networkId)
		} else {
			server.Raise(tx.QueryRow(ctx, `SELECT count(*) FROM network_dns_custom_host WHERE network_id = $1`, networkId).Scan(&used))
			used += facts.published
		}
		if limit <= used {
			return nil, sidecar.NewDnsQuotaError(&sidecar.QuotaRefusal{
				LimitKey: key, Limit: limit, Used: used, Upgrade: !standingBinds && limits.UpgradeInTx(ctx, tx, networkId, key, used),
			})
		}
	}
	ownerCount := 0
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT count(*) FROM network_dns_custom_host WHERE network_id = $1 AND owner = $2`,
		networkId,
		owner,
	).Scan(&ownerCount))
	if limit := dnsCustomHostOwnerMaxCount(); limit <= ownerCount {
		return nil, dnsRecordsError(http.StatusConflict, sidecar.DnsApiCodeRefused, "an owner maps at most %d custom hosts (certified_name_max_count)", limit)
	}
	now := server.NowUtc()
	state := sidecar.DnsCustomHostStatePending
	if mode == sidecar.DnsCustomHostModeWeak || strictMx {
		// weak mode is active at once (§12.8 step 2); a strict-mode MX host has nothing of dns's to check
		state = sidecar.DnsCustomHostStateActive
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_dns_custom_host (host, root, network_id, owner, state, caa_mode, effective_caa_chain_ok, create_time)
			VALUES ($1, $2, $3, $4, $5, $6, false, $7)
		`,
		host,
		root,
		networkId,
		owner,
		state,
		mode,
		now,
	))
	if policyHost {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_dns_custom_host SET mail_policy_mx=$2 WHERE host=$1`, host, policyMx))
		if err := snapshot.changePolicyInTx(ctx, tx, now); err != nil {
			return nil, err
		}
	}
	var mapVersion uint64
	if state == sidecar.DnsCustomHostStateActive && !strictMx {
		// a weak-mode host enters the map at once (DNS-M6-03), before the admin event's chain lock
		version, err := DnsRaiseCustomHostMapInTx(ctx, tx, root)
		if err != nil {
			return nil, err
		}
		mapVersion = version
	}
	result := AdminEventResultOk
	if mode == sidecar.DnsCustomHostModeWeak {
		result = AdminEventResultDnsCustomHostWeak
	}
	targetId := networkId
	AddAdminEventInTx(ctx, tx, &AdminEvent{
		NetworkId:  networkId,
		ActorKind:  dnsAdminEventActorKind(request.ActorKind),
		ActorId:    request.ActorId,
		Action:     AdminEventActionDnsCustomHostAdd,
		TargetKind: AdminEventTargetDnsCustomHost,
		TargetId:   &targetId,
		Result:     result,
		RequestId:  request.RequestId,
	})
	row := &DnsCustomHostRow{Host: host, Root: root, NetworkId: networkId, Owner: owner, State: state, CaaMode: mode, MapVersion: mapVersion, CreateTime: now}
	answer := &sidecar.DnsCustomHostAnswer{CustomHost: row.answer()}
	if mode == sidecar.DnsCustomHostModeWeak {
		answer.Disclosure = sidecar.DnsCustomHostWeakDisclosure
	}
	return answer, nil
}

// §12.8's custom-host-remove: whether a row went, or a *sidecar.DnsApiError.
func RemoveDnsCustomHost(ctx context.Context, request *DnsCustomHostRequest) (*sidecar.DnsCustomHostAnswer, error) {
	if !dnsCustomHostLinked() {
		return nil, dnsRecordsUnavailable("the custom-host tables are not linked")
	}
	if request == nil || request.NetworkId == (server.Id{}) || request.Remove == nil {
		return nil, dnsRecordsInvalid("no body")
	}
	host, err := NormalizeNetworkDomain(request.Remove.Host)
	if err != nil {
		return nil, dnsRecordsInvalid("%v", err)
	}
	answer := &sidecar.DnsCustomHostAnswer{}
	server.Tx(ctx, func(tx server.PgTx) {
		if strings.HasPrefix(host, mailPolicyLabel+".") {
			lockDnsCustomHostInTx(ctx, tx, request.NetworkId)
			rows := getDnsCustomHostRowsInTx(ctx, tx, `network_id=$1 AND host=$2`, request.NetworkId, host)
			if len(rows) != 0 && rows[0].mailPolicy() {
				return
			}
		}
		answer.Removed = DnsRemoveCustomHostInTx(ctx, tx, request.NetworkId, host)
		if answer.Removed {
			targetId := request.NetworkId
			AddAdminEventInTx(ctx, tx, &AdminEvent{
				NetworkId:  request.NetworkId,
				ActorKind:  dnsAdminEventActorKind(request.ActorKind),
				ActorId:    request.ActorId,
				Action:     AdminEventActionDnsCustomHostRemove,
				TargetKind: AdminEventTargetDnsCustomHost,
				TargetId:   &targetId,
				Result:     AdminEventResultOk,
				RequestId:  request.RequestId,
			})
		}
	}, server.TxReadCommitted)
	return answer, nil
}

// Removes the network's custom host in the caller's transaction, a strict-mode MX host included, and
// answers whether a row went. The removal's one transaction, which TLS-M6-05's move of the host's
// certificate rows joins (DESIGN-DETAILS 17.2.12). An active TLS host leaving raises the map's version
// (DNS-M6-03), so FS-35's route goes at the next version; call it before the transaction's admin events.
func DnsRemoveCustomHostInTx(ctx context.Context, tx server.PgTx, networkId server.Id, host string) bool {
	if !dnsCustomHostLinked() {
		return false
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	// the host's custom certificates go to custom_revoking, or fail, in the removal's transaction (17.2.12)
	TlsCustomRemoveRowsInTx(ctx, tx, &TlsCustomRemoval{NetworkId: networkId, Host: host})
	return 0 < deleteDnsCustomHostsInTx(ctx, tx, `host = $1 AND network_id = $2`, host, networkId)
}

// Removes every custom host of the network at or under domain in the caller's transaction, as the
// domain's removal and its daily drop do (§7.6): no host outlives the verification it stood on. Answers
// how many went, raising the map's version when an active TLS host was among them, as
// DnsRemoveCustomHostInTx does.
func DnsRemoveDomainCustomHostsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, domain string) int {
	if !dnsCustomHostLinked() {
		return 0
	}
	domain = strings.ToLower(strings.TrimSuffix(domain, "."))
	// the domain's custom certificates go to custom_revoking, or fail, in the removal's transaction (17.2.12)
	TlsCustomRemoveRowsInTx(ctx, tx, &TlsCustomRemoval{NetworkId: networkId, Domain: domain})
	return deleteDnsCustomHostsInTx(ctx, tx, `network_id = $1 AND (host = $2 OR host LIKE '%.' || $2)`, networkId, domain)
}

// Deletes the rows where selects, raising each root's map that loses an active TLS host. Answers how many
// went.
func deleteDnsCustomHostsInTx(ctx context.Context, tx server.PgTx, where string, args ...any) int {
	removedCount := 0
	raiseRoots := []string{}
	result, err := tx.Query(ctx, `DELETE FROM network_dns_custom_host WHERE `+where+` RETURNING root, owner, state`, args...)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var root string
			var owner string
			var state string
			server.Raise(result.Scan(&root, &owner, &state))
			removedCount += 1
			row := &DnsCustomHostRow{Owner: owner}
			if state == sidecar.DnsCustomHostStateActive && !row.StrictMx() && !slices.Contains(raiseRoots, root) {
				raiseRoots = append(raiseRoots, root)
			}
		}
	})
	slices.Sort(raiseRoots)
	for _, root := range raiseRoots {
		_, err := DnsRaiseCustomHostMapInTx(ctx, tx, root)
		server.Raise(err)
	}
	return removedCount
}

// What certs' walk and probe found for a custom host (§12.8 step 3; TLS-M6-04).
type DnsCustomHostResult struct {
	Host string
	// the walk reached the customer's own pin and the probe saw no nonce
	Pass bool
}

// What DnsCustomHostResultInTx did.
type DnsCustomHostOutcome string

const (
	// a pending host went active
	DnsCustomHostOutcomeActivated DnsCustomHostOutcome = "activated"
	// a pending host was refused, its row removed
	DnsCustomHostOutcomeRefused DnsCustomHostOutcome = "refused"
	// an active host's check passed
	DnsCustomHostOutcomeChecked DnsCustomHostOutcome = "checked"
	// an active host's check failed: still mapped, exposed as a weak-mode host is
	DnsCustomHostOutcomeExposed DnsCustomHostOutcome = "exposed"
)

// Applies certs' verdict for a strong-mode host in the caller's transaction (see the file header): at setup,
// while the host is pending, a pass activates it and a failure refuses it with
// custom_host_caa_operator_alias; later, while it is active, a failure clears effective_caa_chain_ok and
// records EX1's exception in an admin event and the network authority notice, the host staying mapped, and a
// pass sets the flag again. ErrDnsCustomHostUnknown for a host no row holds, removed since certs began, and
// for a weak-mode or strict-mode MX host, which certs checks neither way; for a strong-mode host a downgrade
// withholds, ErrDnsCustomHostWithheld as well, with nothing written.
func DnsCustomHostResultInTx(ctx context.Context, tx server.PgTx, result *DnsCustomHostResult) (DnsCustomHostOutcome, error) {
	if !dnsCustomHostLinked() {
		return "", ErrDnsUnlinked
	}
	host := strings.ToLower(strings.TrimSuffix(result.Host, "."))
	var row *DnsCustomHostRow
	selected, err := tx.Query(ctx, `SELECT `+dnsCustomHostColumns+` FROM network_dns_custom_host WHERE host = $1 FOR UPDATE`, host)
	server.WithPgResult(selected, err, func() {
		if selected.Next() {
			row = scanDnsCustomHostRow(selected)
		}
	})
	if row == nil || row.CaaMode != sidecar.DnsCustomHostModeStrong || row.StrictMx() {
		return "", fmt.Errorf("%w: %s", ErrDnsCustomHostUnknown, host)
	}
	// a withheld host is no certs' to judge until a release makes it active again (QD-840): it is in no map,
	// so neither verdict applies, and its flag, row and events stay as they stood
	if row.State == DnsCustomHostStateWithheld {
		return "", fmt.Errorf("%w: %w: %s", ErrDnsCustomHostUnknown, ErrDnsCustomHostWithheld, host)
	}
	targetId := row.NetworkId
	event := &AdminEvent{
		NetworkId:  row.NetworkId,
		ActorKind:  AdminEventActorSystem,
		Action:     AdminEventActionDnsCustomHostCaa,
		TargetKind: AdminEventTargetDnsCustomHost,
		TargetId:   &targetId,
		Result:     AdminEventResultOk,
	}
	var outcome DnsCustomHostOutcome
	switch {
	case row.State == sidecar.DnsCustomHostStatePending && result.Pass:
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_dns_custom_host SET state = $2, effective_caa_chain_ok = true WHERE host = $1`,
			host,
			sidecar.DnsCustomHostStateActive,
		))
		outcome = DnsCustomHostOutcomeActivated
	case row.State == sidecar.DnsCustomHostStatePending:
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_dns_custom_host WHERE host = $1`, host))
		event.Result = AdminEventResultDnsCustomHostOperatorAlias
		outcome = DnsCustomHostOutcomeRefused
	case result.Pass:
		if row.EffectiveCaaChainOk {
			return DnsCustomHostOutcomeChecked, nil
		}
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_dns_custom_host SET effective_caa_chain_ok = true WHERE host = $1`, host))
		outcome = DnsCustomHostOutcomeChecked
	default:
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_dns_custom_host SET effective_caa_chain_ok = false WHERE host = $1`, host))
		event.Result = AdminEventResultDnsCustomHostExposed
		outcome = DnsCustomHostOutcomeExposed
		// the alarm: every Owner and Admin hears that a URnetwork account could be admitted for the host
		oweSecurityNetworkAuthorityNoticeInTx(ctx, tx, row.NetworkId, &SecurityNetworkAuthorityChange{
			ChangeTime: server.NowUtc(),
			Action:     SecurityNetworkAuthorityCustomHostCaa,
		})
	}
	if outcome == DnsCustomHostOutcomeActivated {
		// the host enters the map (DNS-M6-03), before the admin event's chain lock
		if _, err := DnsRaiseCustomHostMapInTx(ctx, tx, row.Root); err != nil {
			return "", err
		}
	}
	AddAdminEventInTx(ctx, tx, event)
	return outcome, nil
}

// DnsCustomHostResultInTx in a transaction of its own.
func DnsCustomHostResultApply(ctx context.Context, result *DnsCustomHostResult) (outcome DnsCustomHostOutcome, returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		outcome, returnErr = DnsCustomHostResultInTx(ctx, tx, result)
	}, server.TxReadCommitted)
	return
}

// GET /network/dns's custom hosts and verified domains, the latter with the challenge target their one-time
// _acme-challenge CNAME names (QD-175). Empty in a binary that does not link MG6.
func getNetworkDnsCustomInTx(ctx context.Context, query server.PgCanQuery, root string, networkId server.Id) ([]sidecar.DnsCustomHost, []sidecar.DnsCustomDomain) {
	hosts := []sidecar.DnsCustomHost{}
	domains := []sidecar.DnsCustomDomain{}
	if !server.SidecarMg6Linked() {
		return hosts, domains
	}
	hosts = getDnsZoneCustomHostsInTx(ctx, query, root, networkId)
	// Only an approved live normal pair is visible to the existing admin
	// console. A receiver's policy and a withdrawn name never are.
	if server.SidecarMailPolicyLinked() {
		now := server.NowUtc()
		rows := getNetworkDnsCustomHostsInTx(ctx, query, networkId)
		for _, row := range rows {
			if row.Root == root && row.mailPolicy() && approvedNormalPolicy(ctx, query, row, rows, now) {
				hosts = append(hosts, *row.answer())
			}
		}
	}
	readiness := map[string]*DnsCustomHostReadinessRow{}
	for _, row := range getDnsCustomHostReadinessInTx(ctx, query, root, networkId, server.NowUtc()) {
		readiness[row.Host] = row
	}
	// The console identifies pending interfaces. A device needs only each mapping's ready flag.
	for index := range hosts {
		host := &hosts[index]
		if row := readiness[host.Host]; row != nil && !host.Ready {
			host.PendingInterfaces = row.PendingInterfaces
		}
	}
	result, err := query.Query(
		ctx,
		`
			SELECT domain, acme_token FROM network_domain
			WHERE network_id = $1 AND verify_time IS NOT NULL AND acme_token IS NOT NULL
			ORDER BY domain
		`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var domain string
			var acmeToken string
			server.Raise(result.Scan(&domain, &acmeToken))
			domains = append(domains, sidecar.DnsCustomDomain{
				Domain: domain, AcmeChallengeTarget: DnsAcmeChallengeTarget(root, acmeToken),
			})
		}
	})
	return hosts, domains
}

// The custom mappings and their current readiness in this zone.
func getDnsZoneCustomHostsInTx(ctx context.Context, query server.PgCanQuery, root string, networkId server.Id) []sidecar.DnsCustomHost {
	hosts := []sidecar.DnsCustomHost{}
	if !server.SidecarMg6Linked() {
		return hosts
	}
	for _, row := range getNetworkDnsCustomHostsInTx(ctx, query, networkId) {
		if row.Root != root || row.mailPolicy() {
			continue
		}
		hosts = append(hosts, *row.answer())
	}
	return hosts
}

// The label below <root> a custom domain's delegated challenges sit under (QD-175).
const dnsAcmeChallengeLabel = "acme"

// <acme_token>.acme.<root> with no final dot, where certs writes a custom domain's DNS-01 values.
func DnsAcmeChallengeTarget(root string, acmeToken string) string {
	return acmeToken + "." + dnsAcmeChallengeLabel + "." + strings.TrimSuffix(dns.CanonicalName(root), ".")
}
