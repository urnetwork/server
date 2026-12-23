package model

// §21.6's list of what a network publishes (TLS-M5-13; I-18): every active
// publish grant, host, port, label or alias, audience, open routes,
// visitors-pay mode and expiry (tls-4), paged for the hourly check that looks
// each name up against the blocklists.
//
// The grants are the projection's, not a table's: nothing in Postgres lists
// them, so this pages the networks that have a log (network_acl_head, MG2)
// and asks this process's installed source for each one's grants, as a gate
// asks for a network's verified state (SetApprovalGateStates). A process with
// no source answers ErrTlsPublishedNamesUnavailable and never an empty list,
// so a check that cannot read the grants does not pass for one that found
// none. A source that fails for one network fails the page, for the same
// reason: the check retries rather than skip a network.
//
// A grant past its expiry at now is dropped here whatever the source
// answered. A page ends at Limit names and its cursor is the last name it
// gave, so a network's names may span pages and none is given twice. One
// grant is served under each of the network's labels, aliases and custom
// hosts. The order includes the full name because the same label may be
// served under multiple roots.
//
// taskworker installs the source over its gate cache
// (tls_published_names_served.go has the join; QD-770).
//
// On Community (owner decision 816; D-TLS-16, D-ABUSE-9) no server holds the
// publish grants, so a Community network's hosts are its live tls/
// registrations as sockets sees them: while Community's rules hold at api
// (NetworkLogLocalSettings.CommunityLocal), the walk takes, in the same id
// order, each network with a live label or alias and no log, and a network
// whose log is its own devices' (networkLogLocalOf), Community's or a Pro
// network's with no compute plan, lists each live
// tls/<port>/<host> its listing holds (TlsLiveNamesSource, sockets'
// SocketStore.LiveTlsNames), the system publish's included, every one open:
// audience public with open routes, under each name the network serves it
// (TlsPublishedNamesOf). A free network with a log is in a downgrade's grace:
// it lists its frozen projection's grants and its live registrations both,
// so the check sees every name its gates may admit there whichever way they
// read it (question storage-plan-gates-in-grace), a grant keeping its own
// terms where a registration names the same host, port and name. A hosted
// plan's network before its base 1 lists nothing, as its gates admit nothing.
// A process with no live-names source fails the page at
// a Community network, as one with no grants source fails the list.

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
)

// This process cannot list published names: it does not link MG2, or no
// source is installed.
var ErrTlsPublishedNamesUnavailable = errors.New("tls published names are unavailable in this process")

// One active publish grant of a network, tls/<port>/<host>, under one name it
// is served by.
type TlsPublishedName struct {
	NetworkId server.Id
	// The grant's host, one label as the network's document names it, a glob
	// kept.
	Host string
	Port int
	// The name it is served under: Host under the network's edge label, or
	// under an alias when Alias is set. Label is a live label or alias of the
	// network in a root (dns_label), the name <Host>.<Label>.<root>; Alias is
	// an active custom host of the network under one of its verified domains
	// whose owner is Host, served as itself (§12.8). Neither is set where the
	// network holds no such name, so nothing serves the grant.
	Label string
	Alias string
	// The served name in full as a visitor's SNI names it, lowercase with no
	// trailing dot: <Host>.<Label>.<root>, <Label>.<root> for @, or Alias.
	// Empty with Label and Alias.
	Name string
	// members, members-device, link, public, accounts or invited.
	Audience protocol.AclAudience
	// Whether some route of the endpoint's table is optional or public, so
	// §21's checks read the name as reachable by anyone (tls-4; §13.7, owner
	// decision 811). False where the publishers' grants disagree.
	OpenRoutes bool
	// off, ask or required (tls-4; §13.7, owner decisions 812, 813);
	// unspecified where the publishers' grants disagree.
	VisitorPays protocol.AclVisitorPays
	// When the last of its rules ends; zero for none.
	ExpireTime time.Time
}

// Where a page resumes: after this name, in (network, host, port, label,
// alias, name) order. A cursor written before Name was added resumes before
// the named entries with the same prefix, so it may revisit a name.
type TlsPublishedNamesCursor struct {
	NetworkId server.Id `json:"network_id"`
	Host      string    `json:"host"`
	Port      int       `json:"port"`
	Label     string    `json:"label"`
	Alias     string    `json:"alias"`
	Name      string    `json:"name,omitempty"`
}

// A network's active publish grants at now, from its newest verified
// projection, one name for each name a grant is served under. A network with
// none answers an empty list and no error.
type TlsPublishedNamesSource func(ctx context.Context, networkId server.Id, now time.Time) ([]*TlsPublishedName, error)

var tlsPublishedNamesSource atomic.Pointer[TlsPublishedNamesSource]

// Installs where this process reads each network's publish grants; nil
// removes it, and every list answers unavailable.
func SetTlsPublishedNamesSource(source TlsPublishedNamesSource) {
	if source == nil {
		tlsPublishedNamesSource.Store(nil)
		return
	}
	tlsPublishedNamesSource.Store(&source)
}

// A Community network's live tls/ names (the file header): each
// tls/<port>/<host> a live registration of the network holds in sockets'
// listing, as SocketStore.LiveTlsNames answers them. A listing it cannot read,
// or reads only in part, answers an error, never a short list.
type TlsLiveNamesSource func(ctx context.Context, networkId server.Id) ([]string, error)

var tlsLiveNamesSource atomic.Pointer[TlsLiveNamesSource]

// Installs where this process reads a Community network's live tls/ names; nil
// removes it, and a page that reaches a Community network answers unavailable.
func SetTlsLiveNamesSource(source TlsLiveNamesSource) {
	if source == nil {
		tlsLiveNamesSource.Store(nil)
		return
	}
	tlsLiveNamesSource.Store(&source)
}

// Tunables of the list.
type TlsPublishedNamesSettings struct {
	// The hourly published-names pass also reads live program-page
	// listeners on networks with a hosted projection.
	IncludeProgramShares bool
	// The most names one page gives.
	Limit int
	// Networks read from network_acl_head at a time, and from dns_label's live
	// labels and aliases where Community's rules hold.
	NetworkBatchCount int
}

func DefaultTlsPublishedNamesSettings() *TlsPublishedNamesSettings {
	return &TlsPublishedNamesSettings{
		Limit:             1000,
		NetworkBatchCount: 200,
	}
}

func tlsPublishedNameCompare(a *TlsPublishedName, b *TlsPublishedName) int {
	return cmp.Or(
		cmp.Compare(a.Host, b.Host),
		cmp.Compare(a.Port, b.Port),
		cmp.Compare(a.Label, b.Label),
		cmp.Compare(a.Alias, b.Alias),
		cmp.Compare(a.Name, b.Name),
	)
}

// The networks with a log from afterNetworkId on in id order, itself too
// when inclusive, at most limit.
func tlsPublishedNamesNetworks(ctx context.Context, afterNetworkId server.Id, inclusive bool, limit int) (networkIds []server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_id
				FROM network_acl_head
				WHERE $1 < network_id OR ($2 AND network_id = $1)
				ORDER BY network_id
				LIMIT $3
			`,
			afterNetworkId,
			inclusive,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				networkIds = append(networkIds, networkId)
			}
		})
	})
	return
}

// One network the list pages: one with a log, whose grants the source gives,
// or one with a live label or alias and no log, whose names only Community's
// rule lists (the file header).
type tlsPublishedNamesNetwork struct {
	networkId server.Id
	head      bool
}

// The networks the list pages from afterNetworkId on in id order, itself too
// when inclusive, at most limit: those with a log, and where community, every
// network with a live label or alias in dns_label and no log, the names
// tlsedge routes. Each side reads at most limit networks in its own index's
// order.
func tlsPublishedNamesWalk(ctx context.Context, afterNetworkId server.Id, inclusive bool, limit int, community bool) []*tlsPublishedNamesNetwork {
	networks := []*tlsPublishedNamesNetwork{}
	if !community {
		for _, networkId := range tlsPublishedNamesNetworks(ctx, afterNetworkId, inclusive, limit) {
			networks = append(networks, &tlsPublishedNamesNetwork{networkId: networkId, head: true})
		}
		return networks
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_id, head
				FROM (
					(
						SELECT network_id, true AS head
						FROM network_acl_head
						WHERE $1 < network_id OR ($2 AND network_id = $1)
						ORDER BY network_id
						LIMIT $3
					)
					UNION ALL
					(
						SELECT DISTINCT dns_label.network_id, false AS head
						FROM dns_label
						WHERE
							dns_label.network_id IS NOT NULL AND
							($1 < dns_label.network_id OR ($2 AND dns_label.network_id = $1)) AND
							dns_label.state = $4 AND
							dns_label.kind IN ($5, $6) AND
							NOT EXISTS (
								SELECT 1
								FROM network_acl_head
								WHERE network_acl_head.network_id = dns_label.network_id
							)
						ORDER BY dns_label.network_id
						LIMIT $3
					)
				) networks
				ORDER BY network_id
				LIMIT $3
			`,
			afterNetworkId,
			inclusive,
			limit,
			DnsLabelStateLive,
			DnsLabelKindLabel,
			DnsLabelKindAlias,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				network := &tlsPublishedNamesNetwork{}
				server.Raise(result.Scan(&network.networkId, &network.head))
				networks = append(networks, network)
			}
		})
	})
	return networks
}

// A name's place in the list's order but for its network.
type tlsPublishedNameKey struct {
	host  string
	port  int
	label string
	alias string
	name  string
}

// One network's names at now (the file header): a network with a log, its
// grants from source; and where community and the network's tier, read at the
// source of truth, is free, its live tls/ registrations beside them from the
// live-names source, each name a grant active at now already lists keeping the
// grant's terms. A network with no log whose tier is paid lists nothing. A
// source that fails, or no live-names source where one is needed, fails the
// network.
func tlsPublishedNamesOfNetwork(
	ctx context.Context,
	source TlsPublishedNamesSource,
	liveSourcePointer *TlsLiveNamesSource,
	network *tlsPublishedNamesNetwork,
	now time.Time,
	community bool,
	includeProgramShares bool,
) ([]*TlsPublishedName, error) {
	names := []*TlsPublishedName{}
	if network.head {
		published, err := source(ctx, network.networkId, now)
		if err != nil {
			return nil, err
		}
		names = append(names, published...)
	}
	communityTier := false
	if community {
		server.Db(ctx, func(conn server.PgConn) {
			communityTier = isNetworkLogLocalWithQuery(ctx, conn, network.networkId)
		})
	}
	if !communityTier && !includeProgramShares {
		return names, nil
	}
	if liveSourcePointer == nil {
		return nil, ErrTlsPublishedNamesUnavailable
	}
	liveNames, err := (*liveSourcePointer)(ctx, network.networkId)
	if err != nil {
		return nil, err
	}
	if !communityTier {
		liveNames = programShareLeases(liveNames)
		if len(liveNames) == 0 {
			return names, nil
		}
	}
	granted := map[tlsPublishedNameKey]bool{}
	for _, name := range names {
		if name != nil && (name.ExpireTime.IsZero() || now.Before(name.ExpireTime)) {
			granted[tlsPublishedNameKey{host: name.Host, port: name.Port, label: name.Label, alias: name.Alias, name: name.Name}] = true
		}
	}
	for _, name := range tlsLivePublishedNamesOf(ctx, network.networkId, liveNames) {
		if !granted[tlsPublishedNameKey{host: name.Host, port: name.Port, label: name.Label, alias: name.Alias, name: name.Name}] {
			names = append(names, name)
		}
	}
	return names, nil
}

// The list's names of a network's live tls/ registrations (D-TLS-16's
// published-names part): each tls/<port>/<host> of liveNames read as a grant
// of audience public with open routes, every one open, since the front holds
// the grant's terms itself and a host the edge routes is public whatever its
// terms (D-ABUSE-9), and joined to the names the network serves it under
// (TlsPublishedNamesOf). None has an expiry, the registration's own ending
// with its lease, or a visitors-pay mode, which the front's request gives. A
// name no tls/ grammar reads is left out: ValidateListen admits none and
// tlsedge routes none.
func tlsLivePublishedNamesOf(ctx context.Context, networkId server.Id, liveNames []string) []*TlsPublishedName {
	grants := []*sidecar.AclPublishedName{}
	for _, liveName := range liveNames {
		name, namespace, err := sidecar.ParseSocketName(liveName)
		if err != nil || namespace != sidecar.SocketNamespaceTls {
			continue
		}
		// tls/<port>/<host>, three segments, as the grammar holds it
		segments := strings.Split(name, "/")
		port, err := strconv.Atoi(segments[1])
		if err != nil {
			continue
		}
		grants = append(grants, &sidecar.AclPublishedName{
			Host:       segments[2],
			Port:       port,
			Agreed:     true,
			Audience:   protocol.AclAudience_ACL_AUDIENCE_PUBLIC,
			OpenRoutes: true,
		})
	}
	return TlsPublishedNamesOf(ctx, networkId, grants)
}

// One page of every network's active publish grants at now, after cursor, nil
// for the first page, and where Community's rules hold, of every Community
// network's live tls/ registrations (the file header). The returned cursor
// resumes after the page's last name, and is nil once the list is done.
func ListTlsPublishedNames(ctx context.Context, cursor *TlsPublishedNamesCursor, now time.Time) ([]*TlsPublishedName, *TlsPublishedNamesCursor, error) {
	return ListTlsPublishedNamesWithSettings(ctx, cursor, now, DefaultTlsPublishedNamesSettings())
}

func ListTlsPublishedNamesWithSettings(
	ctx context.Context,
	cursor *TlsPublishedNamesCursor,
	now time.Time,
	settings *TlsPublishedNamesSettings,
) ([]*TlsPublishedName, *TlsPublishedNamesCursor, error) {
	sourcePointer := tlsPublishedNamesSource.Load()
	if !server.SidecarMg2Linked() || sourcePointer == nil {
		return nil, nil, ErrTlsPublishedNamesUnavailable
	}
	source := *sourcePointer
	localSettings := GetNetworkLogLocalSettings()
	if localSettings.Unknown {
		// a list without Community's names would read as their removal
		return nil, nil, ErrTlsPublishedNamesUnavailable
	}
	community := localSettings.CommunityLocal
	names := []*TlsPublishedName{}
	afterNetworkId := server.Id{}
	inclusive := false
	if cursor != nil {
		afterNetworkId = cursor.NetworkId
		inclusive = true
	}
	for {
		networks := tlsPublishedNamesWalk(ctx, afterNetworkId, inclusive, settings.NetworkBatchCount, community)
		if len(networks) == 0 {
			return names, nil, nil
		}
		for _, network := range networks {
			networkId := network.networkId
			published, err := tlsPublishedNamesOfNetwork(ctx, source, tlsLiveNamesSource.Load(), network, now, community, settings.IncludeProgramShares)
			if err != nil {
				return nil, nil, err
			}
			active := []*TlsPublishedName{}
			for _, name := range published {
				if name == nil {
					continue
				}
				if !name.ExpireTime.IsZero() && !now.Before(name.ExpireTime) {
					continue
				}
				if cursor != nil && cursor.NetworkId == networkId {
					after := &TlsPublishedName{Host: cursor.Host, Port: cursor.Port, Label: cursor.Label, Alias: cursor.Alias, Name: cursor.Name}
					if tlsPublishedNameCompare(name, after) <= 0 {
						continue
					}
				}
				// the list's network, whatever the source wrote
				listed := *name
				listed.NetworkId = networkId
				active = append(active, &listed)
			}
			slices.SortFunc(active, tlsPublishedNameCompare)
			for _, name := range active {
				if settings.Limit <= len(names) {
					last := names[len(names)-1]
					return names, &TlsPublishedNamesCursor{
						NetworkId: last.NetworkId,
						Host:      last.Host,
						Port:      last.Port,
						Label:     last.Label,
						Alias:     last.Alias,
						Name:      last.Name,
					}, nil
				}
				names = append(names, name)
			}
		}
		afterNetworkId = networks[len(networks)-1].networkId
		inclusive = false
	}
}
