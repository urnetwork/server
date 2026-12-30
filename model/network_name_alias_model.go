package model

// The public address under a name, <name>.ur.network, when the name moves (sidecar DESIGN-NAMES.md S6). It stays the
// displaced network's for the 90 days it retires (dns_alias_model.go), and tombstones as every alias does. A tombstone
// is for good, with one exception: the network that has the name by an X claim or a person's decision takes the address
// anew once the 90 days are over.
//
// Mail never moves with it. network_name_mail names the network that first received mail at an address, from the moment
// an address that answers its label's records belongs to a network with mail on, and is never changed or deleted. At an
// address whose mail was another network's, the alias row carries dnsservice.DnsAliasNoMail: a null MX at every name,
// and no MTA-STS, DKIM or TLSA record.

import (
	"context"
	"errors"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
)

// What the address under a name is to its network, as the routes answer it (the sdk's SidecarNameAddress*).
const (
	NetworkNameAddressOff      = "off"
	NetworkNameAddressOpening  = "opening"
	NetworkNameAddressOn       = "on"
	NetworkNameAddressRetiring = "retiring"
	NetworkNameAddressWaiting  = "waiting"
	NetworkNameAddressNever    = "never"
)

// One dns_label row that holds the name, a label's own or an address's.
type networkNameAlias struct {
	root          string
	networkId     *server.Id
	kind          string
	state         string
	stateTime     time.Time
	certifiedTime *time.Time
	// the network still exists
	networkFound bool
}

// Every address under the name, in every root, and a label that is the same text.
func getNetworkNameAliasesInTx(ctx context.Context, query server.PgCanQuery, name string) []*networkNameAlias {
	aliases := []*networkNameAlias{}
	if !dnsAliasLinked() {
		return aliases
	}
	result, err := query.Query(
		ctx,
		`
			SELECT
				dns_label.root, dns_label.network_id, dns_label.kind, dns_label.state, dns_label.state_time,
				dns_label.certified_time, network.network_id IS NOT NULL
			FROM dns_label
			LEFT JOIN network ON network.network_id = dns_label.network_id
			WHERE dns_label.label = $1
			ORDER BY dns_label.root
		`,
		name,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			alias := &networkNameAlias{}
			server.Raise(result.Scan(
				&alias.root, &alias.networkId, &alias.kind, &alias.state, &alias.stateTime, &alias.certifiedTime, &alias.networkFound,
			))
			aliases = append(aliases, alias)
		}
	})
	return aliases
}

// When another network than its last one can have the address: the end of its 90 days. A deletion tombstones an address
// at once, so its days count from there; one that retired has had them. zero is never, as for a restore's ownerless row.
func (self *networkNameAlias) freeTime() time.Time {
	window := DefaultDnsAliasSettings().RetiringWindow
	switch {
	case self.kind != DnsLabelKindAlias || self.networkId == nil:
		return time.Time{}
	case self.state == DnsLabelStateRetiring:
		return self.stateTime.Add(window)
	case self.state == DnsLabelStateTombstoned && !self.networkFound:
		return self.stateTime.Add(window)
	case self.state == DnsLabelStateTombstoned:
		return self.stateTime
	}
	return time.Time{}
}

// Whether the network has the name by a claim or a decision, which alone gives a used address a new network.
func networkNameBoundInTx(ctx context.Context, query server.PgCanQuery, name string, networkId server.Id, now time.Time) bool {
	binding := getNetworkNameBindingInTx(ctx, query, name, now)
	return binding != nil && binding.NetworkId != nil && *binding.NetworkId == networkId
}

// Gives a tombstoned address to the network that has its name now, in a claim's transaction (claimDnsAliasInTx), which
// holds the network's label and zone locks. False where the address isn't free for it.
func rebindNetworkNameAliasInTx(ctx context.Context, tx server.PgTx, root string, name string, networkId server.Id, now time.Time) bool {
	if !server.NetworkNamesLinked() || !networkNameBoundInTx(ctx, tx, name, networkId, now) {
		return false
	}
	for _, alias := range getNetworkNameAliasesInTx(ctx, tx, name) {
		if alias.root != root || alias.state != DnsLabelStateTombstoned {
			continue
		}
		if freeTime := alias.freeTime(); freeTime.IsZero() || now.Before(freeTime) {
			return false
		}
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE dns_label SET network_id = $3, state = $4, state_time = $5, certified_time = NULL
				WHERE root = $1 AND label = $2 AND kind = $6 AND state = $7
			`,
			root,
			name,
			networkId,
			DnsLabelStateLive,
			now.UTC(),
			DnsLabelKindAlias,
			DnsLabelStateTombstoned,
		))
		if tag.RowsAffected() != 1 {
			return false
		}
		addNetworkNameHistoryInTx(ctx, tx, &networkNameHistoryRow{name: name, toNetworkId: &networkId, cause: NetworkNameCauseAddress}, now)
		return true
	}
	return false
}

// An address that came to another network, and since when it is that one's.
type MovedNetworkNameAddress struct {
	Name  string
	Since time.Time
}

// The addresses that came to another network, by name after after, at most limit: public, as the certificates for them are.
func GetMovedNetworkNameAddresses(ctx context.Context, after string, limit int) []*MovedNetworkNameAddress {
	addresses := []*MovedNetworkNameAddress{}
	if !server.NetworkNamesLinked() {
		return addresses
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_name, max(create_time) FROM network_name_history
				WHERE cause = '`+NetworkNameCauseAddress+`' AND $1 < network_name
				GROUP BY network_name
				ORDER BY network_name
				LIMIT $2
			`,
			after,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				address := &MovedNetworkNameAddress{}
				server.Raise(result.Scan(&address.Name, &address.Since))
				addresses = append(addresses, address)
			}
		})
	})
	return addresses
}

// Whether the network's name waits for a claim or a case, so that nothing about its address changes (section 3).
func networkNameFrozenInTx(ctx context.Context, query server.PgCanQuery, networkId server.Id, name string) bool {
	now := server.NowUtc()
	return server.NetworkNamesLinked() &&
		(networkNameKeptInTx(ctx, query, &networkId, name, now) || networkNameCaseOpenInTx(ctx, query, name, nil, now))
}

// Whether dns_label holds the name as the network's own address and nothing else, which keeps the network from no name:
// it goes back to a name whose address it never gave up, or gives up now.
func networkNameAddressOwnInTx(ctx context.Context, query server.PgCanQuery, name string, networkId server.Id) bool {
	aliases := getNetworkNameAliasesInTx(ctx, query, name)
	for _, alias := range aliases {
		if alias.kind != DnsLabelKindAlias || alias.networkId == nil || *alias.networkId != networkId || alias.state == DnsLabelStateTombstoned {
			return false
		}
	}
	return 0 < len(aliases)
}

// The network takes its own retiring address back while it has the name, in a claim's transaction (claimDnsAliasInTx),
// which holds its label and zone locks: the address is live again, the root's CAA that kept every authority from issuing
// for it leaves, and its records, which never stopped answering, wait for the next certificate as any address's do. nil
// where the address isn't the network's own, or ended.
func reviveDnsAliasInTx(
	ctx context.Context,
	tx server.PgTx,
	root string,
	name string,
	request *DnsAliasRequest,
	now time.Time,
	settings *DnsAliasSettings,
) (*sidecar.DnsAliasAnswer, error) {
	retiring := false
	held, err := tx.Query(
		ctx,
		`
			SELECT true FROM dns_label
			WHERE root = $1 AND label = $2 AND network_id = $3 AND kind = $4 AND state = $5
			FOR UPDATE
		`,
		root,
		name,
		request.NetworkId,
		DnsLabelKindAlias,
		DnsLabelStateRetiring,
	)
	server.WithPgResult(held, err, func() {
		if held.Next() {
			server.Raise(held.Scan(&retiring))
		}
	})
	if !retiring {
		return nil, nil
	}
	// the CAA leaves while the address still retires: the root writes nothing at a live address
	result, err := DnsWriteInTx(ctx, tx, &DnsWriteArgs{
		Root: root,
		Deletes: []dnsservice.DnsRecordKey{
			(&dnsservice.DnsRecordSet{Owner: name + "." + root, Type: dns.TypeCAA, Kind: dnsservice.DnsRecordKindSystem}).Key(),
		},
	})
	if err != nil {
		return nil, err
	}
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE dns_label SET state = $5, state_time = $6, certified_time = NULL
			WHERE root = $1 AND label = $2 AND network_id = $3 AND kind = $4 AND state = $7
		`,
		root,
		name,
		request.NetworkId,
		DnsLabelKindAlias,
		DnsLabelStateLive,
		now.UTC(),
		DnsLabelStateRetiring,
	))
	if tag.RowsAffected() != 1 {
		return nil, errors.New("the retiring address changed under its lock")
	}
	touchDnsLabelMapInTx(ctx, tx, root, request.NetworkId, result.Serial)
	targetId := request.NetworkId
	AddAdminEventInTx(ctx, tx, &AdminEvent{
		NetworkId: request.NetworkId, ActorKind: dnsAdminEventActorKind(request.ActorKind), ActorId: request.ActorId,
		Action: AdminEventActionDnsAliasClaim, TargetKind: AdminEventTargetDnsLabel, TargetId: &targetId, Result: AdminEventResultOk,
		RequestId: request.RequestId,
	})
	return dnsAliasAnswer(root, &dnsAliasRow{name: name, state: DnsLabelStateLive, stateTime: now}, settings), nil
}

// Whether the address carries no mail for the network: another one received mail there first.
func networkNameNoMailInTx(ctx context.Context, query server.PgCanQuery, root string, name string, networkId server.Id) bool {
	return server.NetworkNamesLinked() && networkNameExistsInTx(
		ctx,
		query,
		`SELECT EXISTS (SELECT 1 FROM network_name_mail WHERE root = $1 AND alias = $2 AND network_id <> $3)`,
		root,
		name,
		networkId,
	)
}

// Keeps, for good, that the network receives mail at each address of its own that answers its label's records. Called
// where either begins: a certificate for the address (DnsAliasCertifiedInTx), and mail turned on (EnableMailInTx). The
// first network at an address stays its mail's only one.
func keepNetworkNameMailInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) {
	if !server.NetworkNamesLinked() || !dnsAliasLinked() || !server.SidecarMg7Linked() {
		return
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_name_mail (root, alias, network_id, create_time)
			SELECT dns_label.root, dns_label.label, dns_label.network_id, $2
			FROM dns_label
			WHERE dns_label.network_id = $1 AND dns_label.kind = $3 AND dns_label.state IN ($4, $5) AND
				dns_label.certified_time IS NOT NULL AND
				EXISTS (SELECT 1 FROM mail_network WHERE mail_network.network_id = $1)
			ON CONFLICT (root, alias) DO NOTHING
		`,
		networkId,
		now.UTC(),
		DnsLabelKindAlias,
		DnsLabelStateLive,
		DnsLabelStateRetiring,
	))
}

// The address under the network's name, and those of its earlier names that still end.
type NetworkNameAddress struct {
	Host   string
	State  string
	Until  time.Time
	NoMail bool
}

func getNetworkNameAddressesInTx(
	ctx context.Context,
	query server.PgCanQuery,
	root string,
	networkId server.Id,
	name string,
	now time.Time,
) (address *NetworkNameAddress, retiring []*NetworkNameAddress) {
	if !dnsAliasLinked() || root == "" {
		return nil, nil
	}
	host := func(alias string) string {
		return alias + "." + dnsHostRoot(root)
	}
	window := DefaultDnsAliasSettings().RetiringWindow
	for _, row := range getNetworkDnsAliasRowsInTx(ctx, query, root, networkId) {
		if row.state == DnsLabelStateRetiring && row.name != name {
			retiring = append(retiring, &NetworkNameAddress{
				Host: host(row.name), State: NetworkNameAddressRetiring, Until: row.stateTime.Add(window),
				NoMail: networkNameNoMailInTx(ctx, query, root, row.name, networkId),
			})
		}
	}
	address = &NetworkNameAddress{Host: host(name), State: NetworkNameAddressOff, NoMail: networkNameNoMailInTx(ctx, query, root, name, networkId)}
	if sidecar.ValidateDnsName(name) != nil {
		address.State = NetworkNameAddressNever
		return
	}
	for _, alias := range getNetworkNameAliasesInTx(ctx, query, name) {
		if alias.root != root {
			continue
		}
		own := alias.networkId != nil && *alias.networkId == networkId
		freeTime := alias.freeTime()
		switch {
		case alias.kind == DnsLabelKindAlias && own && alias.state == DnsLabelStateLive && alias.certifiedTime != nil:
			address.State = NetworkNameAddressOn
		case alias.kind == DnsLabelKindAlias && own && alias.state == DnsLabelStateLive:
			address.State = NetworkNameAddressOpening
		case alias.kind == DnsLabelKindAlias && own && alias.state == DnsLabelStateRetiring:
			address.State = NetworkNameAddressRetiring
			address.Until = freeTime
		case freeTime.IsZero() || !networkNameBoundInTx(ctx, query, name, networkId, now):
			address.State = NetworkNameAddressNever
		case now.Before(freeTime) || alias.state == DnsLabelStateRetiring:
			address.State = NetworkNameAddressWaiting
			address.Until = freeTime
		}
	}
	return
}

func dnsHostRoot(root string) string {
	if root != "" && root[len(root)-1] == '.' {
		return root[:len(root)-1]
	}
	return root
}
