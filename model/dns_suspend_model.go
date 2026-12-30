package model

// §12.9's abuse hooks (DNS-M5-14; R-DNS-5, I-14; RESOLUTIONS
// plan-DNS-metadata-rows #5): SuspendZone, SuspendHost and Restore withhold a
// network's records, MX included, and return them, each within one write plus
// the TTL. The rows stay: a withheld row leaves the journal as a delete and
// every snapshot. Restore puts back the records still due at the lift, with
// copy rows and Community edge addresses recomputed for that same write.
//
//   - A zone suspension is network_dns_zone's reason and until, and a withheld
//     owner at each of the zone's apexes, its label and each live alias, so a
//     suspended zone answers NODATA at its apex and NXDOMAIN below it, its
//     wildcard included. Until passing lifts it at the next taskworker pass
//     (LiftExpiredDnsSuspensions); writes to the zone are refused meanwhile.
//   - A host suspension is a withheld owner at <host>.<apex> for each apex,
//     whose own rows and every row below it are withheld, so * no longer covers
//     it and it answers NODATA for every type. Until
//     network_dns_host_suspension has §2.8's v9 row the withheld owner's row in
//     network_dns_record is the suspension itself.
//   - tlsedge and mxedge read the same state through the label map
//     (DnsLabelMapSince): each change moves the network's names' change serial.
//   - Before a root's restore serial is published, hooks set only their rows,
//     so §19.10's abuse step lands in the snapshot the edges reload (§12.6).
//     Once that snapshot is published, changes visible to edges wait until
//     the restore clears and the journal can deliver them.
//   - Every change plans copy rows in its own journal row, as every writer does
//     (dnsservice.PlanCopyRows over what edges serve once it commits; QD-1190):
//     at and below a withheld owner nothing, so a suspension keeps the copies it
//     withholds, and above one what its existing needs, so the empty
//     non-terminal over a multi-label host takes its copy with the suspension
//     and drops it with Restore. Restore plans over the rows it returns, so a
//     copy the zone stopped needing while it was withheld is deleted with no
//     journal row rather than returned, and one it started needing comes back
//     with them.
//   - RemoveExpiredDnsChallenges deletes a suspension's expired challenges and
//     canaries with no journal row, since no edge holds them, and plans the
//     withheld copies around them over what the suspension's lift will serve
//     (removeWithheldDnsRowsInTx), so no copy is left standing alone.
//
// Every hook is idempotent by network and host: a second call finds nothing to
// change and writes nothing. Each runs in a transaction of its own, holds no
// transaction across Redis, and needs MG5 (and MG2 for the apexes).

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
)

var (
	// A host SuspendHost or Restore cannot name: empty, @, a wildcard, or no name.
	ErrDnsHostInvalid = errors.New("dns host invalid")
	// A zone suspension's reason that is empty or past its column.
	ErrDnsSuspendReason = errors.New("dns suspension reason invalid")
)

// What a suspension keeps (§12.9).
type DnsSuspendSettings struct {
	// The longest reason a zone suspension keeps, in bytes: network_dns_zone's
	// suspend_reason column, 64 characters, which a longer value would fail.
	// Non-positive refuses every reason.
	ReasonMaxLength int
}

func DefaultDnsSuspendSettings() *DnsSuspendSettings {
	return &DnsSuspendSettings{
		ReasonMaxLength: 64,
	}
}

// What a hook changes: the zone's suspension and the hosts it withholds.
type dnsSuspension struct {
	zoneSuspended bool
	reason        string
	until         *time.Time
	// relative host names, as SuspendHost takes them
	hosts map[string]bool
}

// Withholds every record of the network's zones until Restore or until (§12.9).
// reason is an opaque word for staff, never content; until nil holds until a
// lift. A zone already suspended takes the new reason and until.
func SuspendZone(ctx context.Context, networkId server.Id, reason string, until *time.Time) error {
	if reason == "" || DefaultDnsSuspendSettings().ReasonMaxLength < len(reason) {
		return fmt.Errorf("%w: %d bytes", ErrDnsSuspendReason, len(reason))
	}
	return changeDnsSuspension(ctx, networkId, func(suspension *dnsSuspension) {
		suspension.zoneSuspended = true
		suspension.reason = reason
		suspension.until = until
	})
}

// Withholds host and everything below it in each of the network's zones, so
// it answers NODATA for every type and * no longer covers it (§12.9). host is
// relative to the zone's apex, as shop or a.shop.
func SuspendHost(ctx context.Context, networkId server.Id, host string) error {
	host, err := dnsSuspendHost(host)
	if err != nil {
		return err
	}
	return changeDnsSuspension(ctx, networkId, func(suspension *dnsSuspension) {
		suspension.hosts[host] = true
	})
}

// Returns what a suspension withheld: the zone's for host "", else that host's.
// A zone still suspended keeps a lifted host's rows withheld until it lifts too.
// A Community zone's edge addresses follow its verification at the lift.
func Restore(ctx context.Context, networkId server.Id, host string) error {
	if host == "" {
		return changeDnsSuspension(ctx, networkId, liftDnsZoneSuspension)
	}
	host, err := dnsSuspendHost(host)
	if err != nil {
		return err
	}
	return changeDnsSuspension(ctx, networkId, func(suspension *dnsSuspension) {
		delete(suspension.hosts, host)
	})
}

func liftDnsZoneSuspension(suspension *dnsSuspension) {
	suspension.zoneSuspended = false
	suspension.reason = ""
	suspension.until = nil
}

// Lifts every zone suspension whose current until has passed at now. Returns
// how many networks had a zone lifted.
func LiftExpiredDnsSuspensions(ctx context.Context, now time.Time) (int, error) {
	if !server.SidecarMg5Linked() {
		return 0, nil
	}
	type dueZone struct {
		root      string
		networkId server.Id
	}
	zones := []dueZone{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT root, network_id FROM network_dns_zone WHERE suspend_until <= $1`,
			now.UTC(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var zone dueZone
				server.Raise(result.Scan(&zone.root, &zone.networkId))
				zones = append(zones, zone)
			}
		})
	})
	liftedNetworks := map[server.Id]bool{}
	errs := []error{}
	for _, zone := range zones {
		lifted, err := changeDnsSuspensionAtRoot(ctx, zone.root, zone.networkId, &now, liftDnsZoneSuspension)
		if err != nil {
			errs = append(errs, err)
		}
		if lifted {
			liftedNetworks[zone.networkId] = true
		}
	}
	return len(liftedNetworks), errors.Join(errs...)
}

// host as a suspension keys it: lowercase, no final dot, a name below an apex.
func dnsSuspendHost(host string) (string, error) {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "" || host == "@" || strings.Contains(host, "*") {
		return "", fmt.Errorf("%w: %q", ErrDnsHostInvalid, host)
	}
	if _, ok := dns.IsDomainName(host); !ok {
		return "", fmt.Errorf("%w: %q", ErrDnsHostInvalid, host)
	}
	return host, nil
}

// Whether a suspension leaves a row visible: under a zone suspension only the
// withheld owners at the apexes, else every row but those at or below a
// suspended host, whose withheld owners are visible themselves.
func dnsSuspensionVisible(suspension *dnsSuspension, apexes []string) func(set *dnsservice.DnsRecordSet) bool {
	zoneSuspended := suspension.zoneSuspended
	hostMarkers := []string{}
	for _, apex := range apexes {
		for host := range suspension.hosts {
			hostMarkers = append(hostMarkers, host+"."+apex)
		}
	}
	return func(set *dnsservice.DnsRecordSet) bool {
		if zoneSuspended {
			return set.Kind == dnsservice.DnsRecordKindWithheld && slices.Contains(apexes, set.Owner)
		}
		if set.Kind == dnsservice.DnsRecordKindWithheld {
			return true
		}
		return !slices.ContainsFunc(hostMarkers, func(marker string) bool { return dnsOwnerAtOrBelow(set.Owner, marker) })
	}
}

// Runs change on each of the network's zones, each in a transaction of its own.
func changeDnsSuspension(ctx context.Context, networkId server.Id, change func(suspension *dnsSuspension)) error {
	if !server.SidecarMg5Linked() {
		return ErrDnsUnlinked
	}
	var roots []string
	server.Db(ctx, func(conn server.PgConn) {
		roots = getNetworkDnsRootsInTx(ctx, conn, networkId)
	})
	slices.Sort(roots)
	for _, root := range roots {
		if _, err := changeDnsSuspensionAtRoot(ctx, root, networkId, nil, change); err != nil {
			return err
		}
	}
	return nil
}

// An automatic lift passes a cutoff so a suspension extended after selection
// is checked again under the zone's lock. A manual change passes nil.
func changeDnsSuspensionAtRoot(ctx context.Context, root string, networkId server.Id, cutoff *time.Time, change func(suspension *dnsSuspension)) (bool, error) {
	changed := false
	err := dnsCatchRefusal(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			var returnErr error
			changed, returnErr = changeDnsSuspensionInTx(ctx, tx, root, networkId, cutoff, change)
			if returnErr != nil {
				panic(dnsWriteRefusal{err: returnErr})
			}
		}, server.TxReadCommitted)
	})
	return changed && err == nil, err
}

// The suspension as it stands: network_dns_zone's reason and until, its row
// locked, and the hosts whose withheld owners stored holds below an apex. In tx
// under the zone's lock.
func getDnsSuspensionInTx(ctx context.Context, tx server.PgTx, root string, networkId server.Id, apexes []string, stored []*dnsStoredRow) *dnsSuspension {
	suspension := &dnsSuspension{hosts: map[string]bool{}}
	var reason *string
	result, err := tx.Query(
		ctx,
		`SELECT suspend_reason, suspend_until FROM network_dns_zone WHERE root = $1 AND network_id = $2 FOR UPDATE`,
		root,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&reason, &suspension.until))
		}
	})
	if reason != nil {
		suspension.zoneSuspended = true
		suspension.reason = *reason
	}
	for _, row := range stored {
		if row.set.Kind != dnsservice.DnsRecordKindWithheld || slices.Contains(apexes, row.set.Owner) {
			continue
		}
		for _, apex := range apexes {
			if host, found := strings.CutSuffix(row.set.Owner, "."+apex); found {
				suspension.hosts[host] = true
			}
		}
	}
	return suspension
}

// A copy whose changes leave self as it is.
func (self *dnsSuspension) clone() *dnsSuspension {
	return &dnsSuspension{
		zoneSuspended: self.zoneSuspended,
		reason:        self.reason,
		until:         self.until,
		hosts:         maps.Clone(self.hosts),
	}
}

// What a change of a zone's suspension does to its rows.
type dnsSuspensionRows struct {
	// The journal's: rows edges serve again or for the first time, and rows
	// they stop serving that go.
	upserts []dnsservice.DnsRecordSet
	deletes []dnsservice.DnsRecordKey
	// Rows edges stop serving that stay stored, withheld, for Restore. They
	// leave the journal as deletes.
	withholds []dnsservice.DnsRecordKey
	// Rows that change with no journal row: never seen by an edge, before or
	// after.
	quietInserts []dnsservice.DnsRecordSet
	quietDeletes []dnsservice.DnsRecordKey
	// What edges serve once the change commits.
	served []dnsservice.DnsRecordSet
}

// What the zone's suspension changing from before to after asks of its rows,
// stored being every row the zone holds: the withheld owners after asks for,
// one at each apex while the zone is suspended and one at each host under each
// apex, and every other row withheld or served again as after leaves it
// visible. A user row withheld while before left it visible is the
// downgrade's (DNS-M6-07), and no change here releases it. Copy rows are
// planned apart (planCopies).
func planDnsSuspensionRows(stored []*dnsStoredRow, apexes []string, before *dnsSuspension, after *dnsSuspension) *dnsSuspensionRows {
	visibleBefore := dnsSuspensionVisible(before, apexes)
	markers := map[string]bool{}
	for _, apex := range apexes {
		if after.zoneSuspended {
			markers[apex] = true
		}
		for host := range after.hosts {
			markers[host+"."+apex] = true
		}
	}
	visible := dnsSuspensionVisible(after, apexes)

	rows := &dnsSuspensionRows{}
	held := map[string]bool{}
	for _, row := range stored {
		set := row.set
		if set.Kind == dnsservice.DnsRecordKindWithheld {
			held[set.Owner] = true
			if !markers[set.Owner] {
				if row.withheld {
					rows.quietDeletes = append(rows.quietDeletes, set.Key())
				} else {
					rows.deletes = append(rows.deletes, set.Key())
				}
				continue
			}
		}
		switch {
		case !row.withheld && !visible(&set):
			rows.withholds = append(rows.withholds, set.Key())
		case row.withheld && visible(&set) && set.Kind == dnsservice.DnsRecordKindUser && visibleBefore(&set):
			// withheld by the downgrade, not by a suspension: it stays
		case row.withheld && visible(&set):
			rows.upserts = append(rows.upserts, set)
		case !row.withheld:
			rows.served = append(rows.served, set)
		}
	}
	markerOwners := []string{}
	for owner := range markers {
		markerOwners = append(markerOwners, owner)
	}
	slices.Sort(markerOwners)
	for _, owner := range markerOwners {
		if held[owner] {
			continue
		}
		set := dnsservice.DnsRecordSet{Owner: owner, Type: dnsservice.DnsWithheldType, Kind: dnsservice.DnsRecordKindWithheld}
		if visible(&set) {
			rows.upserts = append(rows.upserts, set)
		} else {
			rows.quietInserts = append(rows.quietInserts, set)
		}
	}
	// what stays served, and what is served again or for the first time
	rows.served = append(rows.served, rows.upserts...)
	return rows
}

// Applies D-DNS-13 to the label's apex and wildcard before planning copy rows.
// Existing user records and records at other owners keep their restore behavior.
func (self *dnsSuspensionRows) reconcileCommunityEdge(apex string, stored []*dnsStoredRow, verified bool) {
	ttl := dnsZoneTtl().Edge
	edgeRows := append(dnsSystemEdgeRows(apex, ttl), dnsSystemEdgeRows("*."+apex, ttl)...)
	for _, set := range edgeRows {
		row := dnsZoneRowAt(stored, set.Owner, set.Type)
		switch {
		case verified && row == nil:
			self.upserts = append(self.upserts, set)
			self.served = append(self.served, set)
		case !verified && row != nil && row.set.Kind == dnsservice.DnsRecordKindEdge:
			key := set.Key()
			matches := func(candidate dnsservice.DnsRecordSet) bool { return candidate.Key() == key }
			self.served = slices.DeleteFunc(self.served, matches)
			if row.withheld {
				self.upserts = slices.DeleteFunc(self.upserts, matches)
				self.quietDeletes = append(self.quietDeletes, key)
			} else {
				self.deletes = append(self.deletes, key)
			}
		}
	}
}

// Adds the copy rows what edges serve once the change commits needs, as every
// writer plans them (dnsservice.PlanCopyRows; QD-1190), apexes being the
// zone's: at and below a withheld owner nothing, and above one what its
// existing needs, an empty non-terminal over a multi-label host among them. A
// copy the change would serve again that the zone no longer needs, its owner's
// rows gone or covered no more while it was withheld, is deleted with no
// journal row, since no edge holds it.
func (self *dnsSuspensionRows) planCopies(apexes []string) {
	released := map[dnsservice.DnsRecordKey]bool{}
	for index := range self.upserts {
		released[self.upserts[index].Key()] = true
	}
	copyUpserts := []dnsservice.DnsRecordSet{}
	copyDeletes := []dnsservice.DnsRecordKey{}
	unreleased := map[dnsservice.DnsRecordKey]bool{}
	for _, apex := range apexes {
		apexUpserts, apexDeletes := dnsservice.PlanCopyRows(apex, self.served)
		copyUpserts = append(copyUpserts, apexUpserts...)
		copyDeletes = append(copyDeletes, apexDeletes...)
		for _, key := range apexDeletes {
			if released[key] {
				unreleased[key] = true
				self.quietDeletes = append(self.quietDeletes, key)
			} else {
				self.deletes = append(self.deletes, key)
			}
		}
	}
	self.upserts = slices.DeleteFunc(self.upserts, func(set dnsservice.DnsRecordSet) bool {
		return unreleased[set.Key()]
	})
	self.upserts = append(self.upserts, copyUpserts...)
	self.served = dnsservice.DnsRowsAfter(self.served, copyUpserts, copyDeletes)
}

// Stores a row of a suspended zone that no edge serves, for the zone's Restore to serve with the rest, in tx under the
// zone's lock, with no journal row. A row the zone holds there already stays as it is.
func insertWithheldDnsRowInTx(ctx context.Context, tx server.PgTx, root string, networkId server.Id, set *dnsservice.DnsRecordSet, now time.Time) {
	rdata := set.Rdata
	if rdata == nil {
		rdata = []string{}
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_dns_record (root, owner, rrtype, network_id, kind, ttl, rdata, create_time, withheld_time)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8)
			ON CONFLICT (root, owner, rrtype) DO NOTHING
		`,
		root, set.Owner, int32(set.Type), networkId, string(set.Kind), int64(set.Ttl), rdata, now,
	))
}

// Puts sets in place of the rows at managed that a suspension withholds, with no journal row, since no edge holds them:
// what a removal changes of a suspended zone or host (I-15), so that the lift serves the records without the device it
// removed. Nothing changes unless a row of kind stands withheld there, as of a zone that holds no such record or whose
// row edges serve. In tx, which takes the zone's lock.
func replaceWithheldDnsRowsInTx(ctx context.Context, tx server.PgTx, root string, networkId server.Id, kind dnsservice.DnsRecordKind, managed []dnsservice.DnsRecordKey, sets []dnsservice.DnsRecordSet) {
	lockDnsZoneInTx(ctx, tx, root, networkId)
	if !slices.ContainsFunc(getDnsZoneRowsInTx(ctx, tx, root, networkId), func(row *dnsStoredRow) bool {
		return row.withheld && row.set.Kind == kind && slices.Contains(managed, row.set.Key())
	}) {
		return
	}
	now := server.NowUtc()
	replaced := map[dnsservice.DnsRecordKey]bool{}
	for index := range sets {
		set := &sets[index]
		replaced[set.Key()] = true
		insertWithheldDnsRowInTx(ctx, tx, root, networkId, set, now)
		rdata := set.Rdata
		if rdata == nil {
			rdata = []string{}
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_dns_record SET kind = $5, ttl = $6, rdata = $7
				WHERE root = $1 AND owner = $2 AND rrtype = $3 AND network_id = $4 AND withheld_time IS NOT NULL
			`,
			root, set.Owner, int32(set.Type), networkId, string(set.Kind), int64(set.Ttl), rdata,
		))
	}
	removeWithheldDnsRowsInTx(ctx, tx, root, networkId, slices.DeleteFunc(slices.Clone(managed), func(key dnsservice.DnsRecordKey) bool {
		return replaced[key]
	}))
}

// One zone's change, in its own transaction: the suspension it asks for, as
// the visible rows it leaves and the copy rows they need, diffed against what
// edges hold now.
func changeDnsSuspensionInTx(ctx context.Context, tx server.PgTx, root string, networkId server.Id, cutoff *time.Time, change func(suspension *dnsSuspension)) (bool, error) {
	lockDnsZoneInTx(ctx, tx, root, networkId)
	if isDnsNetworkWithdrawnInTx(ctx, tx, root, networkId) {
		// a deleted network's zone and records are gone, so there is nothing to withhold, and a zone row or a
		// withheld owner written now would never go
		return false, nil
	}
	if cutoff == nil {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_dns_zone (root, network_id, create_time) VALUES ($1, $2, $3)
				ON CONFLICT (root, network_id) DO NOTHING
			`,
			root,
			networkId,
			server.NowUtc(),
		))
	}
	apexes := getDnsZoneApexesInTx(ctx, tx, root, networkId)
	stored := getDnsZoneRowsInTx(ctx, tx, root, networkId)
	before := getDnsSuspensionInTx(ctx, tx, root, networkId, apexes, stored)
	if cutoff != nil && (!before.zoneSuspended || before.until == nil || before.until.After(*cutoff)) {
		return false, nil
	}

	// DNS writes take the zone lock before the root row. Taking the same
	// root lock as CommitDnsRestore makes the unpublished snapshot boundary
	// authoritative through the end of this transaction.
	var restoring bool
	var serialColumn int64
	var restoreIncidentId *server.Id
	server.Raise(tx.QueryRow(ctx, `SELECT restoring, serial, restore_incident_id FROM dns_root WHERE root = $1 FOR UPDATE`, root).
		Scan(&restoring, &serialColumn, &restoreIncidentId))
	now := server.NowUtc()

	suspension := before.clone()
	change(suspension)
	visible := dnsSuspensionVisible(suspension, apexes)

	rows := planDnsSuspensionRows(stored, apexes, before, suspension)
	var communityVerified *bool
	if before.zoneSuspended && !suspension.zoneSuspended && len(apexes) > 0 && networkId != (server.Id{}) {
		if verified, community := dnsZoneVerificationWithQuery(ctx, tx, networkId, now); community {
			communityVerified = &verified
			rows.reconcileCommunityEdge(apexes[0], stored, verified)
		}
	}
	rows.planCopies(apexes)
	upserts := rows.upserts
	deletes := rows.deletes
	withholds := rows.withholds
	quietInserts := rows.quietInserts
	quietDeletes := rows.quietDeletes

	var mapSerial uint64
	journaled := 0 < len(upserts)+len(deletes)+len(withholds)
	switch {
	case restoring && restoreIncidentId != nil && journaled:
		return false, fmt.Errorf("%w: %s", dnsservice.ErrDnsRestoring, root)
	case restoring:
		// rows only, so the snapshot the edges reload carries it
		quietInserts = append(quietInserts, upserts...)
		quietDeletes = append(quietDeletes, deletes...)
		for _, key := range withholds {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_dns_record SET withheld_time = $4 WHERE root = $1 AND owner = $2 AND rrtype = $3`,
				root, key.Owner, int32(key.Type), now,
			))
		}
		if journaled {
			mapSerial = dnsSerialFromColumn(serialColumn) + 1
		}
	case journaled:
		serial, err := dnsCommitInTx(ctx, tx, &dnsservice.DnsZoneWrite{
			Root:      root,
			NetworkId: dnsSidecarId(networkId),
			Upserts:   upserts,
			Deletes:   deletes,
		}, now, withholds)
		if err != nil {
			return false, err
		}
		mapSerial = serial
		server.AddTxPostCommit(tx, "dns_write:"+root, func() any {
			DnsWritePost(context.Background(), root, serial, networkId)
			return nil
		})
	}
	for _, set := range quietInserts {
		withheldTime := &now
		if restoring && visible(&set) {
			withheldTime = nil
		}
		rdata := set.Rdata
		if rdata == nil {
			rdata = []string{}
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_dns_record (root, owner, rrtype, network_id, kind, ttl, rdata, create_time, withheld_time)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
				ON CONFLICT (root, owner, rrtype) DO UPDATE SET withheld_time = EXCLUDED.withheld_time
			`,
			root, set.Owner, int32(set.Type), networkId, string(set.Kind), int64(set.Ttl), rdata, now, withheldTime,
		))
	}
	for _, key := range quietDeletes {
		server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM network_dns_record WHERE root = $1 AND owner = $2 AND rrtype = $3`,
			root, key.Owner, int32(key.Type),
		))
	}
	var reasonColumn *string
	if suspension.zoneSuspended {
		reasonColumn = &suspension.reason
	} else {
		suspension.until = nil
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_dns_zone SET
				suspend_reason = $3, suspend_until = $4,
				edge_wildcard = COALESCE($5, edge_wildcard), edge_apex = COALESCE($5, edge_apex)
			WHERE root = $1 AND network_id = $2
		`,
		root,
		networkId,
		reasonColumn,
		suspension.until,
		communityVerified,
	))
	if 0 < mapSerial {
		touchDnsLabelMapInTx(ctx, tx, root, networkId, mapSerial)
	}
	return true, nil
}

// Deletes the zone's rows at keys that a suspension withholds, with no journal
// row, since no edge holds them: RemoveExpiredDnsChallenges' removal of a
// suspension's expired challenges and canaries. A key the zone does not hold
// withheld is left alone. The withheld copy rows around them follow, planned
// as every writer plans copies (dnsservice.PlanCopyRows), over what edges will
// serve once every suspension over a deleted row lifts, the zone's and each
// host's at or above one: a withheld copy that plan drops is deleted, so a copy
// whose owner held only what went is not left standing alone, and one it adds
// is written withheld. Only withheld copies change: what edges serve now is
// the journal's writers', and so is everything under a suspension the plan
// leaves standing. Restore plans again over what it returns, so a change to
// the zone before the lift costs nothing here. In tx under the zone's lock;
// returns how many of keys went.
func removeWithheldDnsRowsInTx(ctx context.Context, tx server.PgTx, root string, networkId server.Id, keys []dnsservice.DnsRecordKey) int {
	now := server.NowUtc()
	removing := map[dnsservice.DnsRecordKey]bool{}
	for _, key := range keys {
		removing[key] = true
	}
	apexes := getDnsZoneApexesInTx(ctx, tx, root, networkId)
	stored := getDnsZoneRowsInTx(ctx, tx, root, networkId)
	removed := []dnsservice.DnsRecordKey{}
	remaining := []*dnsStoredRow{}
	for _, row := range stored {
		if row.withheld && removing[row.set.Key()] {
			removed = append(removed, row.set.Key())
		} else {
			remaining = append(remaining, row)
		}
	}
	if len(removed) == 0 {
		return 0
	}
	suspension := getDnsSuspensionInTx(ctx, tx, root, networkId, apexes, stored)
	visible := dnsSuspensionVisible(suspension, apexes)
	// every suspension over a deleted row lifted: the zone's, and each host
	// whose withheld owner is at or above one
	lifted := suspension.clone()
	lifted.zoneSuspended = false
	for host := range suspension.hosts {
		for _, apex := range apexes {
			marker := host + "." + apex
			if slices.ContainsFunc(removed, func(key dnsservice.DnsRecordKey) bool { return dnsOwnerAtOrBelow(key.Owner, marker) }) {
				delete(lifted.hosts, host)
			}
		}
	}
	liftedRows := planDnsSuspensionRows(remaining, apexes, suspension, lifted)
	withheldCopies := map[dnsservice.DnsRecordKey]bool{}
	for _, row := range remaining {
		if row.withheld && row.set.Kind == dnsservice.DnsRecordKindCopy {
			withheldCopies[row.set.Key()] = true
		}
	}
	quietDeletes := slices.Clone(removed)
	quietInserts := []dnsservice.DnsRecordSet{}
	for _, apex := range apexes {
		copyUpserts, copyDeletes := dnsservice.PlanCopyRows(apex, liftedRows.served)
		for _, key := range copyDeletes {
			if withheldCopies[key] {
				quietDeletes = append(quietDeletes, key)
			}
		}
		for index := range copyUpserts {
			if !visible(&copyUpserts[index]) {
				quietInserts = append(quietInserts, copyUpserts[index])
			}
		}
	}
	for _, key := range quietDeletes {
		server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM network_dns_record WHERE root = $1 AND owner = $2 AND rrtype = $3`,
			root, key.Owner, int32(key.Type),
		))
	}
	for _, set := range quietInserts {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_dns_record (root, owner, rrtype, network_id, kind, ttl, rdata, create_time, withheld_time)
				VALUES ($1, $2, $3, $4, $5, 0, '{}', $6, $6)
				ON CONFLICT (root, owner, rrtype) DO NOTHING
			`,
			root, set.Owner, int32(set.Type), networkId, string(set.Kind), now,
		))
	}
	return len(removed)
}
