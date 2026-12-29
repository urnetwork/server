package model

// §12.7's system records (DNS-M5-11, DNS-M7-01; R-DNS-1, R-DNS-2, R-DNS-9,
// D-DNS-6, D-SMTP-5, D-SMTP-19): each zone's set is one pure function of its
// state, so every toggle recomputes the whole set rather than patching it, and
// M8's mail rows join this one place.
//
//   - <net>.<root> with mail off (M5): @ and * MX 0 . (RFC 7505), @ and * TXT
//     v=spf1 -all, and _dmarc p=reject with strict alignment, never ruf or fo;
//     * A and AAAA, kind edge, only with an edge grant, and @'s only while the
//     apex is published (plan-DNS-edge-record-trigger). * is never a CNAME.
//     So mail is refused at once wherever this set gives a name an address, and
//     no sender falls back to that address (RFC 5321 §5.1): @ and mcp hold the
//     null MX themselves, and every other name answers *'s, by a copy row where
//     it holds rows of its own. A member's own A or AAAA is theirs, and keeps
//     what they write beside it.
//     _dmarc carries its rua once the zone has a report token and dns.yml a
//     report host (below), and p=reject stands without it.
//   - <net>.<root> with mail on (M7): @'s and *'s MX 10 mx.<net>.<root>, so
//     every burner label under * takes mail with no record and no state (F10;
//     §15.9); mx A and AAAA, kind router, which an edge answers from the router
//     interfaces whose 25 banner passes (§12.6); and b, the envelope domain
//     (§14.6), MX 10 mx.<net>.<root> and TXT v=spf1 include:_spf.<root> ~all.
//     @, * and mx have SPF -all, since SPF never aligns on the header domain
//     (D-SMTP-5). Mail off takes all of it back to the M5 set. _25._tcp.mx's
//     TLSA is /dns/key-record's (DNS-M7-02), and a direct MX's addresses at mx
//     are DNS-M7-03's, which this function's state then carries: rows of kind
//     direct in place of the router rows, a family with no address having
//     none (dns_direct_mx_model.go).
//   - With mail on (M8; DNS-M8-01, reading 15): _mta-sts TXT v=STSv1; id=<n>,
//     n the id of the policy the receivers serve for the zone's mail host
//     (sidecar.MtaStsPolicyId), and _smtp._tls TXT v=TLSRPTv1;
//     rua=mailto:<token>@<report host>, both TTL mail_policy. The token is the
//     network's report token (network_dns_zone.report_token,
//     plan-DNS-rua-token), minted with the zone's set, and the report host
//     dns.yml's root_records report_mx, so no code names a platform host; the
//     same rua joins _dmarc. A zone with no token or no report host publishes
//     _dmarc with no rua, keeping p=reject, and no _smtp._tls, whose rua RFC
//     8460 requires. A Team scope's set (dns_scope_model.go) is this same
//     function at the scope's apex, with the network's token and no MTA-STS
//     policy, so no _mta-sts, since no receiver serves one for a scope
//     (QD-1206); a burner domain publishes no policy (RFC 8461 §3.4).
//   - <root> (reading 19): SOA, NS and their glue, CAA per §13.8 with iodef,
//     @ TXT v=spf1 -all, @ MX 10 to the report host, @ A and AAAA kind edge
//     when the apex redirects, _dmarc strict with psd=y once company mail has
//     left, _psl and _spf (reading 16), each from dns.yml's root_records, so
//     no code names a platform host. _spf lists smtpedge.yml's sending
//     addresses (M9; DNS-M9-02), which the dns block's host sets beside
//     dns.yml, and stays v=spf1 -all with none; the same addresses' PTRs are
//     the edges' reverse zones, which take no row (dnsservice/reverse.go).
//   - A Team network's delegated _domainkey.<domain> zones (v1, §14.6; plan
//     reading 17): one delegated row at its label apex naming each apex,
//     which DnsSetDelegatedZonesInTx writes for the domains SMTP-M9-34 gives
//     it (dnsservice/delegated.go).
//
// A reconcile writes only what differs from the stored rows of the owners and
// types its set manages, through §12.6's one write path, and writes no
// journal row when nothing changed. A user row at a managed key is left, since
// keeping users off system keys is the record API's (DNS-M5-12), and §12.7
// refuses users b and mx. Nothing in either set counts against dns_entries:
// system, edge and router kinds are free (§12.7).

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
)

// A label or alias ends the organizational domain walk. A scope inherits
// its network's organization. Only the platform root can carry psd=y.
const dnsDmarcPolicy = "v=DMARC1; p=reject; sp=reject; np=reject; psd=n; adkim=s; aspf=s"
const dnsDmarcBasePolicy = "v=DMARC1; p=reject; sp=reject; np=reject; adkim=s; aspf=s"

// SPF that sends from nowhere (§14.6).
const dnsSpfNone = "v=spf1 -all"

// The local part <root>'s _dmarc reports to, which no 26-character report
// token can equal (plan-DNS-rua-token).
const dnsRootReportLocalPart = "root"

// §12.7's mail owners in a network zone: the mail host, which every MX names
// (owner decision 32), and the envelope domain (§14.6).
const (
	dnsMailHostLabel     = "mx"
	dnsMailEnvelopeLabel = "b"
)

// The owner below <root> whose TXT lists the sending addresses (§14.6;
// reading 16), which every envelope domain's SPF includes.
const dnsSpfIncludeLabel = "_spf"

// The policy records' owners below a zone's apex (RFC 8461 §3.1, RFC 8460
// §3): _mta-sts.<apex> and _smtp._tls.<apex>.
const (
	dnsMtaStsLabel       = "_mta-sts"
	dnsTlsRptOwnerPrefix = "_smtp._tls."
)

// RFC 7505's null MX, mail off's answer at @ and *.
const dnsNullMx = "0 ."

// The preference every mail-on MX takes (§12.7), one host, so any number does.
const dnsMailMxPreference = 10

// What a network zone's system set is a function of: network_dns_zone's state.
type DnsZoneState struct {
	// The root the zone sits in, fully qualified: <root> of _spf.<root>.
	Root string
	// The zone's name: <label>.<root>, fully qualified, below Root.
	Apex string
	// * A and AAAA: an edge grant in the zone, or the system publish
	// (plan-DNS-edge-record-trigger).
	EdgeWildcard bool
	// @ A and AAAA: the apex itself is published.
	EdgeApex bool
	// Mail on: network_dns_zone.mail, which POST /mail/enable sets through
	// DnsSetMailRecordsInTx (MAIL-M7-22).
	Mail bool
	// A direct MX's mail indexer addresses, which mx answers in place of the
	// router interfaces while mail is on (§12.8, owner decision 33;
	// DNS-M7-03), nil for the routers. The zone's own direct rows hold them, so
	// every reconcile writes them back as they are.
	DirectMx []netip.Addr
	// The report token, report host and MTA-STS policy the mail records name
	// (DNS-M8-01). nil names none, as a zone with no token does.
	MailPolicy *DnsZoneMailPolicy
	// The MCP enclave's name, mcp.<label>.<root> (sidecar DESIGN-MCP.md §51.10,
	// §51.22; R-AG-19): the HTTPS record's SVCB presentation, the enclave key
	// set's ECH config list among it, and its A and AAAA of kind edge, from the
	// zone's creation, before any enclave runs. "" publishes none: G-ECH-enclave
	// is closed. Only a network's own zone takes it, never a Team scope's.
	McpEnclaveHttps string
}

// What §12.7's report and policy records read beyond a zone's flags
// (DNS-M8-01; plan-DNS-rua-token).
type DnsZoneMailPolicy struct {
	// network_dns_zone.report_token: 26 lowercase base32 characters, "" while
	// the zone has none.
	ReportToken string
	// dns.yml's root_records report_mx with no final dot, the host every rua
	// sends to, "" while none is configured.
	ReportHost string
	// The policy the receivers serve, whose id _mta-sts carries. nil
	// publishes no _mta-sts.
	MtaSts *sidecar.MtaStsSettings
	// The UTC policy-change stamp. Empty for an older, unregistered zone.
	MtaStsId string
}

// The rua every report record of the zone names, "" when the zone has no
// token or no report host.
func (self *DnsZoneMailPolicy) rua() string {
	if self == nil || self.ReportToken == "" || self.ReportHost == "" {
		return ""
	}
	return "mailto:" + self.ReportToken + "@" + self.ReportHost
}

// A TXT row of one string.
func dnsSystemTxt(owner string, text string, ttl uint32) dnsservice.DnsRecordSet {
	return dnsservice.DnsRecordSet{Owner: owner, Type: dns.TypeTXT, Ttl: ttl, Kind: dnsservice.DnsRecordKindSystem, Rdata: []string{`"` + text + `"`}}
}

// A and AAAA rows of kind edge at owner, answered from the healthy interfaces.
func dnsSystemEdgeRows(owner string, ttl uint32) []dnsservice.DnsRecordSet {
	return []dnsservice.DnsRecordSet{
		{Owner: owner, Type: dns.TypeA, Ttl: ttl, Kind: dnsservice.DnsRecordKindEdge},
		{Owner: owner, Type: dns.TypeAAAA, Ttl: ttl, Kind: dnsservice.DnsRecordKindEdge},
	}
}

// §12.7's <net>.<root> set for state (see the file header), in owner then type
// order, each row held to the wire's rules. Refuses a state whose apex is not
// a zone below its root, since mail's SPF names the root.
func DnsSystemRecords(state *DnsZoneState, ttl *dnsservice.DnsTtlSettings) ([]dnsservice.DnsRecordSet, error) {
	root := dns.CanonicalName(state.Root)
	apex := dns.CanonicalName(state.Apex)
	if root == "." || apex == root || !dns.IsSubDomain(root, apex) {
		return nil, fmt.Errorf("%w: %s is no zone below %q", ErrDnsOwnerOutsideZone, apex, state.Root)
	}
	wildcard := "*." + apex
	dmarc := dnsDmarcBasePolicy
	if dns.CountLabel(apex) == dns.CountLabel(root)+1 {
		dmarc = dnsDmarcPolicy
	}
	rua := state.MailPolicy.rua()
	if rua != "" {
		dmarc += "; rua=" + rua
	}
	mx := []string{dnsNullMx}
	if state.Mail {
		mx = []string{fmt.Sprintf("%d %s.%s", dnsMailMxPreference, dnsMailHostLabel, apex)}
	}
	sets := []dnsservice.DnsRecordSet{
		{Owner: apex, Type: dns.TypeMX, Ttl: ttl.Mx, Kind: dnsservice.DnsRecordKindSystem, Rdata: mx},
		dnsSystemTxt(apex, dnsSpfNone, ttl.MailPolicy),
		{Owner: wildcard, Type: dns.TypeMX, Ttl: ttl.Mx, Kind: dnsservice.DnsRecordKindSystem, Rdata: mx},
		dnsSystemTxt(wildcard, dnsSpfNone, ttl.MailPolicy),
		dnsSystemTxt("_dmarc."+apex, dmarc, ttl.MailPolicy),
	}
	if state.Mail {
		mailHost := dnsMailHostLabel + "." + apex
		envelope := dnsMailEnvelopeLabel + "." + apex
		spfInclude := dnsSpfIncludeLabel + "." + strings.TrimSuffix(root, ".")
		sets = append(sets, dnsMailHostRows(mailHost, state.DirectMx, ttl.MxHost)...)
		sets = append(sets,
			dnsservice.DnsRecordSet{Owner: envelope, Type: dns.TypeMX, Ttl: ttl.Mx, Kind: dnsservice.DnsRecordKindSystem, Rdata: mx},
			dnsSystemTxt(mailHost, dnsSpfNone, ttl.MailPolicy),
			dnsSystemTxt(envelope, "v=spf1 include:"+spfInclude+" ~all", ttl.MailPolicy),
		)
		// M8's policy records (reading 15)
		if policy := state.MailPolicy; policy != nil && policy.MtaSts != nil {
			id := policy.MtaStsId
			if id == "" {
				id = sidecar.MtaStsPolicyId(sidecar.MtaStsPolicy(mailHost, policy.MtaSts), policy.MtaSts)
			}
			sets = append(sets, dnsSystemTxt(dnsMtaStsLabel+"."+apex, "v=STSv1; id="+id, ttl.MailPolicy))
		}
		if rua != "" {
			sets = append(sets, dnsSystemTxt(dnsTlsRptOwnerPrefix+apex, "v=TLSRPTv1; rua="+rua, ttl.MailPolicy))
		}
	}
	if state.EdgeApex {
		sets = append(sets, dnsSystemEdgeRows(apex, ttl.Edge)...)
	}
	if state.McpEnclaveHttps != "" {
		mcpHost := dnsMcpEnclaveLabel + "." + apex
		sets = append(sets, dnsservice.DnsRecordSet{Owner: mcpHost, Type: dns.TypeHTTPS, Ttl: ttl.Edge, Kind: dnsservice.DnsRecordKindSystem,
			Rdata: []string{state.McpEnclaveHttps}})
		sets = append(sets, dnsSystemEdgeRows(mcpHost, ttl.Edge)...)
		// its own addresses keep it from *'s MX, and a sender with no MX tries the address (RFC 5321 §5.1)
		sets = append(sets,
			dnsservice.DnsRecordSet{Owner: mcpHost, Type: dns.TypeMX, Ttl: ttl.Mx, Kind: dnsservice.DnsRecordKindSystem, Rdata: []string{dnsNullMx}},
			dnsSystemTxt(mcpHost, dnsSpfNone, ttl.MailPolicy),
		)
	}
	if state.EdgeWildcard {
		sets = append(sets, dnsSystemEdgeRows(wildcard, ttl.Edge)...)
	}
	for index := range sets {
		if err := sets[index].Validate(root); err != nil {
			return nil, err
		}
	}
	if err := dnsservice.ValidateDmarcRecord(root, dmarc); err != nil {
		return nil, err
	}
	if rua != "" {
		if err := dnsservice.ValidateTlsRptRecord(root, "v=TLSRPTv1; rua="+rua); err != nil {
			return nil, err
		}
	}
	sortDnsRecordSets(sets)
	return sets, nil
}

// The mail host's A and AAAA: a direct MX's, or the router interfaces with none.
func dnsMailHostRows(mailHost string, directMx []netip.Addr, ttl uint32) []dnsservice.DnsRecordSet {
	if directMx != nil {
		return dnsDirectMxRows(mailHost, directMx, ttl)
	}
	return []dnsservice.DnsRecordSet{
		{Owner: mailHost, Type: dns.TypeA, Ttl: ttl, Kind: dnsservice.DnsRecordKindRouter},
		{Owner: mailHost, Type: dns.TypeAAAA, Ttl: ttl, Kind: dnsservice.DnsRecordKindRouter},
	}
}

// A direct MX's A and AAAA at the mail host, each family's addresses in order,
// and none for a family it has no address of (DNS-M7-03).
func dnsDirectMxRows(mailHost string, addresses []netip.Addr, ttl uint32) []dnsservice.DnsRecordSet {
	ipv4s := []string{}
	ipv6s := []string{}
	sorted := slices.Clone(addresses)
	slices.SortFunc(sorted, func(a netip.Addr, b netip.Addr) int { return a.Unmap().Compare(b.Unmap()) })
	for _, address := range sorted {
		if address.Unmap().Is4() {
			ipv4s = append(ipv4s, address.Unmap().String())
		} else {
			ipv6s = append(ipv6s, address.String())
		}
	}
	rows := []dnsservice.DnsRecordSet{}
	if 0 < len(ipv4s) {
		rows = append(rows, dnsservice.DnsRecordSet{Owner: mailHost, Type: dns.TypeA, Ttl: ttl, Kind: dnsservice.DnsRecordKindDirect, Rdata: ipv4s})
	}
	if 0 < len(ipv6s) {
		rows = append(rows, dnsservice.DnsRecordSet{Owner: mailHost, Type: dns.TypeAAAA, Ttl: ttl, Kind: dnsservice.DnsRecordKindDirect, Rdata: ipv6s})
	}
	return rows
}

// The keys a network zone's system set manages: what DnsSystemRecords can
// write at @, *, _dmarc, mx, b, _mta-sts and _smtp._tls, whether mail is on
// or off, so turning it off deletes what turning it on wrote.
func dnsZoneSystemKeys(apex string) []dnsservice.DnsRecordKey {
	apex = dns.CanonicalName(apex)
	wildcard := "*." + apex
	mailHost := dnsMailHostLabel + "." + apex
	envelope := dnsMailEnvelopeLabel + "." + apex
	return []dnsservice.DnsRecordKey{
		{Owner: apex, Type: dns.TypeMX},
		{Owner: apex, Type: dns.TypeTXT},
		{Owner: apex, Type: dns.TypeA},
		{Owner: apex, Type: dns.TypeAAAA},
		{Owner: wildcard, Type: dns.TypeMX},
		{Owner: wildcard, Type: dns.TypeTXT},
		{Owner: wildcard, Type: dns.TypeA},
		{Owner: wildcard, Type: dns.TypeAAAA},
		{Owner: "_dmarc." + apex, Type: dns.TypeTXT},
		{Owner: mailHost, Type: dns.TypeTXT},
		{Owner: mailHost, Type: dns.TypeA},
		{Owner: mailHost, Type: dns.TypeAAAA},
		{Owner: envelope, Type: dns.TypeMX},
		{Owner: envelope, Type: dns.TypeTXT},
		{Owner: dnsMtaStsLabel + "." + apex, Type: dns.TypeTXT},
		{Owner: dnsTlsRptOwnerPrefix + apex, Type: dns.TypeTXT},
		{Owner: dnsMcpEnclaveLabel + "." + apex, Type: dns.TypeHTTPS},
		{Owner: dnsMcpEnclaveLabel + "." + apex, Type: dns.TypeA},
		{Owner: dnsMcpEnclaveLabel + "." + apex, Type: dns.TypeAAAA},
		{Owner: dnsMcpEnclaveLabel + "." + apex, Type: dns.TypeMX},
		{Owner: dnsMcpEnclaveLabel + "." + apex, Type: dns.TypeTXT},
	}
}

// The MCP enclave's own label in every network zone (sidecar DESIGN-MCP.md
// §51.9), which §12.7 refuses to members (dnsservice's validator).
const dnsMcpEnclaveLabel = "mcp"

// Turns a network's mail records in root on or off (§12.7, §14.6, §15.4;
// R-DNS-1, R-DNS-9, D-DNS-6) in the caller's transaction, which must be read
// committed: network_dns_zone.mail, then the zone's whole set recomputed by
// DnsSystemRecords and written through §12.6's path. The zone and its label
// come to be on first need, as /mail/enable is one (§12.5). One journal write a
// transition, none otherwise. POST /mail/enable calls it in the transaction
// that writes mail_network (MAIL-M7-22), and turning mail off calls it with
// mail false. A restoring root answers dnsservice.ErrDnsRestoring and a
// suspended zone ErrDnsZoneSuspended, and the caller rolls back, its own rows
// with the flag, so mail is never on in one table and off in the other. ttl nil
// takes dns.yml's. Returns the write, the last when more than one was made, or
// nil when nothing was written.
//
// Each Team scope set the zone holds turns with it in the same transaction
// (dnsSetWrittenScopesMailInTx), since a scope's set repeats its network's
// mail (§12.7). The system publish's * reads the mail_network row the caller
// adds or drops beside this, which no zone write sees, so once the caller's
// transaction commits it syncs the edge records (SyncDnsEdgeRecordsInProcess),
// as POST /mail/enable does (EnableMail).
func DnsSetMailRecordsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, root string, mail bool, ttl *dnsservice.DnsTtlSettings) (*DnsWriteResult, error) {
	if !server.SidecarMg2Linked() || !server.SidecarMg5Linked() {
		return nil, ErrDnsUnlinked
	}
	if ttl == nil {
		ttl = dnsZoneTtl()
	}
	root = dnsLabelRoot(root)
	// the label's lock, then the zone's, as EnsureNetworkZoneInTx takes them; its write places a new label
	label, err := ensureNetworkLabelForZoneInTx(ctx, tx, networkId, root)
	if err != nil {
		return nil, err
	}
	lockDnsZoneInTx(ctx, tx, root, networkId)
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_dns_zone (root, network_id, create_time, mail) VALUES ($1, $2, $3, $4)
			ON CONFLICT (root, network_id) DO UPDATE SET mail = EXCLUDED.mail
		`,
		root,
		networkId,
		server.NowUtc(),
		mail,
	))
	result, err := EnsureNetworkZoneInTx(ctx, tx, networkId, root, ttl)
	if err != nil {
		return nil, err
	}
	scopeResult, err := dnsSetWrittenScopesMailInTx(ctx, tx, root, networkId, label+"."+root, mail, ttl)
	if err != nil {
		return nil, err
	}
	if scopeResult != nil {
		result = scopeResult
	}
	return result, nil
}

// DnsSetMailRecordsInTx in a transaction of its own.
func DnsSetMailRecords(ctx context.Context, networkId server.Id, root string, mail bool) (*DnsWriteResult, error) {
	var result *DnsWriteResult
	var returnErr error
	err := dnsCatchRefusal(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			result, returnErr = DnsSetMailRecordsInTx(ctx, tx, networkId, root, mail, nil)
			if returnErr != nil {
				panic(dnsWriteRefusal{err: returnErr})
			}
		}, server.TxReadCommitted)
	})
	if err != nil {
		return nil, err
	}
	return result, returnErr
}

// §12.7's <root> set (reading 19) from dns.yml's root_records, in owner then
// type order. A root with no root_records has none: its edges serve nothing
// until it has an SOA.
func DnsRootRecords(root string, settings *dnsservice.DnsSettings) ([]dnsservice.DnsRecordSet, error) {
	root = dns.CanonicalName(root)
	records := settings.RootRecords[root]
	if records == nil {
		return nil, nil
	}
	ttl := &settings.Ttl
	rname := records.SoaRname
	if rname == "" {
		rname = "hostmaster." + root
	}
	rname = dns.CanonicalName(rname)
	nsNames := []string{}
	for _, ns := range settings.Ns {
		nsNames = append(nsNames, ns+"."+root)
	}
	soa := &settings.Soa
	sets := []dnsservice.DnsRecordSet{
		{
			Owner: root, Type: dns.TypeSOA, Ttl: ttl.Ns, Kind: dnsservice.DnsRecordKindSystem,
			// the edge answers the root's serial in place of the 1, and no secondary reads the timers
			Rdata: []string{fmt.Sprintf("%s %s 1 %d %d %d %d", nsNames[0], rname, soa.RefreshSeconds, soa.RetrySeconds, soa.ExpireSeconds, ttl.SoaMinimum)},
		},
		{Owner: root, Type: dns.TypeNS, Ttl: ttl.Ns, Kind: dnsservice.DnsRecordKindSystem, Rdata: nsNames},
		dnsSystemTxt(root, dnsSpfNone, ttl.MailPolicy),
		// the sending addresses smtpedge.yml lists, as the host sets them beside dns.yml (DNS-M9-02),
		// or v=spf1 -all with none
		{Owner: "_spf." + root, Type: dns.TypeTXT, Ttl: ttl.MailPolicy, Kind: dnsservice.DnsRecordKindSystem, Rdata: []string{dnsservice.DnsSpfRdata(settings)}},
	}
	caa := slices.Clone(records.Caa)
	if len(caa) == 0 {
		caa = []string{`0 issue ";"`, `0 issuewild ";"`}
	}
	if records.Iodef != "" {
		caa = append(caa, fmt.Sprintf(`0 iodef "%s"`, records.Iodef))
	}
	sets = append(sets, dnsservice.DnsRecordSet{Owner: root, Type: dns.TypeCAA, Ttl: ttl.Caa, Kind: dnsservice.DnsRecordKindSystem, Rdata: caa})
	mx := []string{"0 ."}
	dmarc := dnsDmarcBasePolicy
	if records.ReportMx != "" {
		reportMx := dns.CanonicalName(records.ReportMx)
		mx = []string{"10 " + reportMx}
		dmarc += "; rua=mailto:" + dnsRootReportLocalPart + "@" + strings.TrimSuffix(reportMx, ".")
	}
	if records.CompanyMailLeft {
		dmarc += "; psd=y"
	}
	if err := dnsservice.ValidateDmarcRecord(root, dmarc); err != nil {
		return nil, err
	}
	sets = append(sets,
		dnsservice.DnsRecordSet{Owner: root, Type: dns.TypeMX, Ttl: ttl.Mx, Kind: dnsservice.DnsRecordKindSystem, Rdata: mx},
		dnsSystemTxt("_dmarc."+root, dmarc, ttl.MailPolicy),
	)
	if records.ApexEdge {
		sets = append(sets, dnsSystemEdgeRows(root, ttl.Edge)...)
	}
	if records.Psl != "" {
		sets = append(sets, dnsSystemTxt("_psl."+root, records.Psl, ttl.MailPolicy))
	}
	for _, ns := range settings.Ns {
		ipv4s := []string{}
		ipv6s := []string{}
		for _, text := range records.Glue[ns] {
			address, err := netip.ParseAddr(text)
			if err != nil {
				return nil, fmt.Errorf("glue %q for %s: %w", text, ns, err)
			}
			if address.Unmap().Is4() {
				ipv4s = append(ipv4s, address.Unmap().String())
			} else {
				ipv6s = append(ipv6s, address.String())
			}
		}
		// ns_host, not the NS set's ns, so a resolver that took a replaced NS's address from the zone moves
		// within the hour (owner decision 810)
		if 0 < len(ipv4s) {
			sets = append(sets, dnsservice.DnsRecordSet{Owner: ns + "." + root, Type: dns.TypeA, Ttl: ttl.NsHost, Kind: dnsservice.DnsRecordKindSystem, Rdata: ipv4s})
		}
		if 0 < len(ipv6s) {
			sets = append(sets, dnsservice.DnsRecordSet{Owner: ns + "." + root, Type: dns.TypeAAAA, Ttl: ttl.NsHost, Kind: dnsservice.DnsRecordKindSystem, Rdata: ipv6s})
		}
	}
	for index := range sets {
		if err := sets[index].Validate(root); err != nil {
			return nil, err
		}
	}
	sortDnsRecordSets(sets)
	return sets, nil
}

// The keys <root>'s set manages: what DnsRootRecords can write at @, _dmarc,
// _psl, _spf and each NS.
func dnsRootSystemKeys(root string, settings *dnsservice.DnsSettings) []dnsservice.DnsRecordKey {
	root = dns.CanonicalName(root)
	keys := []dnsservice.DnsRecordKey{}
	for _, rrType := range []uint16{dns.TypeSOA, dns.TypeNS, dns.TypeCAA, dns.TypeTXT, dns.TypeMX, dns.TypeA, dns.TypeAAAA} {
		keys = append(keys, dnsservice.DnsRecordKey{Owner: root, Type: rrType})
	}
	for _, owner := range []string{"_dmarc." + root, "_psl." + root, "_spf." + root} {
		keys = append(keys, dnsservice.DnsRecordKey{Owner: owner, Type: dns.TypeTXT})
	}
	for _, ns := range settings.Ns {
		keys = append(keys,
			dnsservice.DnsRecordKey{Owner: ns + "." + root, Type: dns.TypeA},
			dnsservice.DnsRecordKey{Owner: ns + "." + root, Type: dns.TypeAAAA},
		)
	}
	return keys
}

// Owner, then type.
func sortDnsRecordSets(sets []dnsservice.DnsRecordSet) {
	slices.SortFunc(sets, func(a dnsservice.DnsRecordSet, b dnsservice.DnsRecordSet) int {
		if order := strings.Compare(a.Owner, b.Owner); order != 0 {
			return order
		}
		return int(a.Type) - int(b.Type)
	})
}

// Whether two rows answer alike.
func dnsRecordSetsEqual(a *dnsservice.DnsRecordSet, b *dnsservice.DnsRecordSet) bool {
	return a.Key() == b.Key() && a.Ttl == b.Ttl && a.Kind == b.Kind && slices.Equal(a.Rdata, b.Rdata)
}

// Writes what desired changes of the zone's managed keys through §12.6's one
// path, or nothing when the stored rows already equal it. A stored user row at
// a managed key is left. Returns nil when nothing was written.
func reconcileDnsSystemRowsInTx(ctx context.Context, tx server.PgTx, root string, networkId server.Id, managed []dnsservice.DnsRecordKey, desired []dnsservice.DnsRecordSet) (*DnsWriteResult, error) {
	lockDnsZoneInTx(ctx, tx, root, networkId)
	managedKeys := map[dnsservice.DnsRecordKey]bool{}
	for _, key := range managed {
		managedKeys[key] = true
	}
	stored := map[dnsservice.DnsRecordKey]*dnsStoredRow{}
	for _, row := range getDnsZoneRowsInTx(ctx, tx, root, networkId) {
		if managedKeys[row.set.Key()] {
			stored[row.set.Key()] = row
		}
	}
	upserts := []dnsservice.DnsRecordSet{}
	wanted := map[dnsservice.DnsRecordKey]bool{}
	for index := range desired {
		set := &desired[index]
		wanted[set.Key()] = true
		row, held := stored[set.Key()]
		switch {
		case held && row.set.Kind == dnsservice.DnsRecordKindUser:
			// the record API's to keep users off system keys
		case held && dnsRecordSetsEqual(&row.set, set):
		default:
			upserts = append(upserts, *set)
		}
	}
	deletes := []dnsservice.DnsRecordKey{}
	for _, key := range managed {
		if row, held := stored[key]; held && !wanted[key] && row.set.Kind != dnsservice.DnsRecordKindUser {
			deletes = append(deletes, key)
		}
	}
	if len(upserts) == 0 && len(deletes) == 0 {
		return nil, nil
	}
	return DnsWriteInTx(ctx, tx, &DnsWriteArgs{Root: root, NetworkId: networkId, Upserts: upserts, Deletes: deletes})
}

// Writes <root>'s own records from settings for every root it lists, each in
// its own transaction, adding each dns_root row first (reading 19). The dns
// API block runs it at start; a changed dns.yml reaches it with the block's
// next start. Returns the first refusal of each root, joined: a restoring root
// waits for the next start.
func DnsReconcileRootRecords(ctx context.Context, settings *dnsservice.DnsSettings) error {
	if !server.SidecarMg5Linked() {
		return ErrDnsUnlinked
	}
	errs := []error{}
	for _, root := range settings.Roots {
		if err := EnsureDnsRoot(ctx, root); err != nil {
			errs = append(errs, err)
			continue
		}
		desired, err := DnsRootRecords(root, settings)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", root, err))
			continue
		}
		var returnErr error
		err = dnsCatchRefusal(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				_, returnErr = reconcileDnsSystemRowsInTx(ctx, tx, root, server.Id{}, dnsRootSystemKeys(root, settings), desired)
				if returnErr != nil {
					panic(dnsWriteRefusal{err: returnErr})
				}
			}, server.TxReadCommitted)
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", root, err))
		}
	}
	return errors.Join(errs...)
}

// The network's existing delegation determines which selector namespace it owns.
// Read it under the same zone lock as the reconcile so a new row cannot replace a
// legacy delegation from an earlier pass.
func dnsDelegatedApexes(ctx context.Context, query server.PgCanQuery, root string, networkId server.Id) []string {
	var apexes []string
	result, err := query.Query(ctx, `
		SELECT rdata FROM network_dns_record
		WHERE network_id = $1 AND root = $2 AND rrtype = $3 AND kind = $4
	`, networkId, root, dnsservice.DnsDelegatedType, dnsservice.DnsRecordKindDelegated)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&apexes))
		}
	})
	return apexes
}

// Delegates each domain's ur._domainkey zone to the network's label zone in root
// (v1, §14.6, D-SMTP-15; plan reading 17; DNS-M9-02), in the caller's
// transaction, which must be read committed: the one delegated row at
// <label>.<root>, written through §12.6's one path, or withdrawn with no
// domain. One journal write when the set changed and none otherwise; nil when
// nothing was written. Which domains is SMTP-M9-34's: a Team network's verified
// ones, each a dotted name of host labels outside every root and reverse zone,
// which dnsservice.NewDnsDelegatedRow refuses otherwise. Needs MG2 and MG5.
func DnsSetDelegatedZonesInTx(ctx context.Context, tx server.PgTx, root string, networkId server.Id, domains []string) (*DnsWriteResult, error) {
	if !server.SidecarMg2Linked() || !server.SidecarMg5Linked() {
		return nil, ErrDnsUnlinked
	}
	if networkId == (server.Id{}) {
		return nil, fmt.Errorf("%w: no network", dnsservice.ErrDnsDelegatedRefused)
	}
	root = dnsLabelRoot(root)
	label, err := EnsureNetworkLabelInTx(ctx, tx, networkId, root)
	if err != nil {
		return nil, err
	}
	apex := label + "." + root
	desired := []dnsservice.DnsRecordSet{}
	if len(domains) != 0 {
		lockDnsZoneInTx(ctx, tx, root, networkId)
		previous := dnsDelegatedApexes(ctx, tx, root, networkId)
		row, err := dnsservice.NewDnsMailDelegatedRow(dnsZoneSettings(), root, apex, domains, previous)
		if err != nil {
			return nil, err
		}
		desired = append(desired, *row)
	}
	managed := []dnsservice.DnsRecordKey{{Owner: apex, Type: dnsservice.DnsDelegatedType}}
	return reconcileDnsSystemRowsInTx(ctx, tx, root, networkId, managed, desired)
}
