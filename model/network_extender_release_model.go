package model

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// The gated tier's tables (connect/EXTENDER.md R3, R4): the durable fleet a
// release draws from, the ledger the release policy reads and writes, the
// block reports the per-country blocked state is derived from, and the
// operator's designations of a tier and a canary.
//
// The policy itself is connect's (connect.ExtenderReleasePolicy); this file
// is its database ledger and the loaders around it, so every replica of the
// api shares one count of requests, releases and reports. Nothing here is on
// a packet path.

// The gated tier with active addresses, which a release draws from (R3):
// every active extender signed into the gated tier, canaries included, since
// a gated canary is placed by its partition like any other gated record.
func GetActiveGatedNetworkExtenders(ctx context.Context) []*NetworkExtenderWithAddresses {
	return getActiveNetworkExtendersWithAddresses(ctx, connect.ExtenderDirectoryTierGated)
}

// Every active extender of one tier with its active addresses, in id order.
func getActiveNetworkExtendersWithAddresses(ctx context.Context, directoryTier int) []*NetworkExtenderWithAddresses {
	extenders := []*NetworkExtenderWithAddresses{}

	server.Db(ctx, func(conn server.PgConn) {
		extenderWithAddresses := map[server.Id]*NetworkExtenderWithAddresses{}
		extenderIds := []server.Id{}

		result, err := conn.Query(
			ctx,
			`
			SELECT
				network_extender.extender_id,
				network_extender.network_id,
				network_extender.client_id,
				network_extender.public_key,
				network_extender.create_time,
				network_extender.tcp_port,
				network_extender.udp_port,
				network_extender.dns_port,
				network_extender.dns_tld,
				network_extender.country_code,
				COALESCE(LOWER(derived_country.country_code::text), ''),
				network_extender.record_issue_time,
				network_extender.directory_tier,
				COALESCE(network_extender.canary_channel, ''),
				CASE WHEN network_extender.reality_public_key_network_id = network_extender.network_id THEN network_extender.reality_public_key END,
				network_extender_address.ip_version,
				network_extender_address.ip,
				network_extender_address.carriers,
				network_extender_address.dns_ports,
				network_extender_address.activate_time,
				network_extender_address.last_publish_time,
				COALESCE(network_extender_address.tcp_port, 0),
				COALESCE(network_extender_address.udp_port, 0)
			FROM network_extender
			INNER JOIN network_extender_address ON
				network_extender_address.extender_id = network_extender.extender_id AND
				network_extender_address.active
			LEFT JOIN derived_location ON
				derived_location.node_kind = $2 AND
				derived_location.node_id = network_extender.extender_id
			LEFT JOIN location AS derived_country ON
				derived_country.location_id = derived_location.country_location_id
			WHERE network_extender.active AND network_extender.directory_tier = $1
				AND (network_extender.canary_channel IS NULL OR network_extender.canary_channel = 'gated')
			ORDER BY network_extender.extender_id, network_extender_address.ip_version
			`,
			directoryTier,
			DerivedLocationNodeKindExtender,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				extender := &NetworkExtender{Active: true}
				address := &NetworkExtenderAddress{Active: true}
				var carriers string
				var dnsPorts string
				server.Raise(result.Scan(
					&extender.ExtenderId,
					&extender.NetworkId,
					&extender.ClientId,
					&extender.PublicKey,
					&extender.CreateTime,
					&extender.TcpPort,
					&extender.UdpPort,
					&extender.DnsPort,
					&extender.DnsTld,
					&extender.CountryCode,
					&extender.DerivedCountryCode,
					&extender.RecordIssueTime,
					&extender.DirectoryTier,
					&extender.CanaryChannel,
					&extender.RealityPublicKey,
					&address.IpVersion,
					&address.Ip,
					&carriers,
					&dnsPorts,
					&address.ActivateTime,
					&address.LastPublishTime,
					&address.TcpPort,
					&address.UdpPort,
				))
				address.ExtenderId = extender.ExtenderId
				address.Carriers = splitExtenderCarriers(carriers)
				address.DnsPorts = splitExtenderDnsPorts(dnsPorts)

				entry, ok := extenderWithAddresses[extender.ExtenderId]
				if !ok {
					entry = &NetworkExtenderWithAddresses{
						Extender:  extender,
						Addresses: []*NetworkExtenderAddress{},
					}
					extenderWithAddresses[extender.ExtenderId] = entry
					extenderIds = append(extenderIds, extender.ExtenderId)
				}
				entry.Addresses = append(entry.Addresses, address)
			}
		})

		for _, extenderId := range extenderIds {
			extenders = append(extenders, extenderWithAddresses[extenderId])
		}
	})

	return extenders
}

// Moves one extender between tiers (R1), the operator's decision. The next
// record signed for it carries the tier; a gated extender's records already
// in client directories expire within a day and are never dripped again.
//
// An extender that ever held a lag.dev measurement certificate had its
// address public, resolvable from a name the certificate logs list, so moving
// it into the gated tier is refused with ErrNetworkExtenderMeasurementExposure
// unless acceptMeasurementExposure is set, and an accepted move withdraws its
// measurement certificates (lag.dev/PLAN.md §2, A9, C9).
func SetNetworkExtenderDirectoryTier(
	ctx context.Context,
	extenderId server.Id,
	directoryTier int,
	acceptMeasurementExposure bool,
) (returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		returnErr = guardNetworkExtenderMeasurementExposureInTx(
			ctx,
			tx,
			extenderId,
			directoryTier != connect.ExtenderDirectoryTierOpen,
			acceptMeasurementExposure,
			"the extender moved to the gated tier",
			server.NowUtc(),
		)
		if returnErr != nil {
			return
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE network_extender
			SET directory_tier = $2
			WHERE extender_id = $1
			`,
			extenderId,
			directoryTier,
		))
	})
	return
}

// Designates one extender a canary of one channel (R4), or none with the
// empty channel. The placement follows from the channel: a dns canary is in
// its continent's sets alone, a gated canary in its gated partition.
//
// Designating an extender that ever held a lag.dev measurement certificate is
// refused with ErrNetworkExtenderMeasurementExposure unless
// acceptMeasurementExposure is set, as for the gated tier (lag.dev/PLAN.md A9,
// C9).
func SetNetworkExtenderCanaryChannel(
	ctx context.Context,
	extenderId server.Id,
	canaryChannel string,
	acceptMeasurementExposure bool,
) (returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		var channel *string
		if canaryChannel = strings.TrimSpace(canaryChannel); canaryChannel != "" {
			channel = &canaryChannel
		}
		returnErr = guardNetworkExtenderMeasurementExposureInTx(
			ctx,
			tx,
			extenderId,
			channel != nil,
			acceptMeasurementExposure,
			"the extender became a canary",
			server.NowUtc(),
		)
		if returnErr != nil {
			return
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE network_extender
			SET canary_channel = $2
			WHERE extender_id = $1
			`,
			extenderId,
			channel,
		))
	})
	return
}

// The release ledger over the database (R3), one per request: the policy's
// counts of requests per identity and vantage and of identities per record
// and country. Replicas serialize admission on identity, vantage and country
// locks. Each attempt of an admission reads and decides in one READ COMMITTED
// transaction that holds them.
//
// A release keeps no country beside its identity, and a country's count keeps
// no identity (owner, 2026-12-11): network_extender_release keeps the
// identity, the record, the epoch and the time of each release, for the
// epoch's disclosures and for whether an identity already holds a record, and
// network_extender_release_country keeps one row for each identity counted
// for a record, with the record, the country and the day, under a random id.
// An identity is counted for a record once in the client window
// (NetworkExtenderReleaseClientWindow), in the country of the release that
// first gives it the record there: a device counted in one country that asks
// from another within the window is not counted there again, and is given the
// record it holds whatever that country's count (ClientCount). Rows the
// release before kept with their country count as they did until they are
// replaced (ReplaceKeptExtenderCountries).
//
// No transaction writes both a count and a row that names the device (owner,
// 2026-12-12). PostgreSQL stamps each row with the id of the transaction that
// wrote it (the xmin column), so a count written with the release that made
// it joined the device to its country exactly. An attempt that counts the
// device for a record it has no count for yet writes those count rows, decided
// as a release is, under the same locks, and nothing of the device; the
// admission then tries again, and the next attempt takes the counts it
// reserved as the device's own and writes the device's request and release
// rows and no count (Transact). A count the last attempt did not take is
// deleted after it; one a crash leaves counts against the record until its
// window ends, which errs toward the cap. The two transactions' ids are still
// near each other, so someone reading the database can pair them by order
// while few releases are made. Only receipts kept on devices, which keep no
// device row here at all, remove that.
type NetworkExtenderReleaseLedger struct {
	ctx         context.Context
	extenderIds map[string]server.Id
}

// The most attempts one admission makes. An attempt that would count the
// device for a record it has no count row for reserves those counts and
// writes nothing of the device, and the next attempt, finding them, writes
// the device's rows, so two attempts are the rule. A third is needed only
// when another admission of the same device or country changed what the
// policy decides in between. The last refuses as unavailable rather than
// reserve again.
const networkExtenderReleaseAdmissionAttempts = 4

var errNetworkExtenderReleaseAdmissionUnsettled = errors.New("the release ledger could not settle the admission")

func NewNetworkExtenderReleaseLedger(ctx context.Context, extenderIds map[string]server.Id) *NetworkExtenderReleaseLedger {
	return &NetworkExtenderReleaseLedger{
		ctx:         ctx,
		extenderIds: extenderIds,
	}
}

// Locks shared budget keys in stable order to avoid deadlocks across replicas.
// Hash collisions only serialize unrelated requests; they never weaken a cap.
// Every attempt holds all three locks while the policy decides, and writes
// either the counts its decision reserves or the device's rows (the ledger's
// comment above); the policy's callback decides again from the start each
// time, as for a retried transaction.
func (self *NetworkExtenderReleaseLedger) Transact(identity []byte, vantage string, countryCode string, _ []string, apply func(connect.ExtenderReleaseLedgerTx)) {
	lockIds := []int64{}
	addLock := func(namespace string, value string) {
		sum := sha256.Sum256([]byte("extender-release\x00" + namespace + "\x00" + value))
		lockIds = append(lockIds, int64(binary.BigEndian.Uint64(sum[:8])))
	}
	addLock("identity", hex.EncodeToString(identity))
	addLock("vantage", vantage)
	// Country-wide serialization keeps lock usage constant even for a large
	// partition. Releases are low-frequency control-plane work; unrelated
	// countries can still proceed concurrently.
	addLock("country", countryCode)
	slices.Sort(lockIds)
	lockIds = slices.Compact(lockIds)
	// the counts the admission's attempts reserved for the device, by key
	reservedCountIds := map[string][]server.Id{}
	for attempt := 1; ; attempt += 1 {
		var view *networkExtenderReleaseTx
		server.Tx(self.ctx, func(tx server.PgTx) {
			for _, lockId := range lockIds {
				server.RaisePgResult(tx.Exec(self.ctx, "SELECT pg_advisory_xact_lock($1)", lockId))
			}
			// a retried transaction decides again from the start
			view = &networkExtenderReleaseTx{
				NetworkExtenderReleaseLedger: self,
				tx:                           tx,
				reservedCountIds:             reservedCountIds,
				takenCounts:                  map[string]int{},
				last:                         attempt == networkExtenderReleaseAdmissionAttempts,
			}
			apply(view)
			view.write()
		}, server.TxReadCommitted)
		// only a committed attempt's reservations are the admission's
		for keyHex, countIds := range view.newCountIds {
			reservedCountIds[keyHex] = append(reservedCountIds[keyHex], countIds...)
		}
		if view.wroteDevice {
			self.removeUntakenCounts(reservedCountIds, view.takenCounts)
			return
		}
	}
}

// Deletes the counts an admission reserved that its last attempt did not
// take, in a transaction of their own. Only the policy's cap reads them, so a
// failure here leaves them to count against their record until their window
// ends, which errs toward the cap, and does not fail the admission, which has
// committed.
func (self *NetworkExtenderReleaseLedger) removeUntakenCounts(reservedCountIds map[string][]server.Id, takenCounts map[string]int) {
	untakenCountIds := []server.Id{}
	for keyHex, countIds := range reservedCountIds {
		untakenCountIds = append(untakenCountIds, countIds[min(takenCounts[keyHex], len(countIds)):]...)
	}
	if len(untakenCountIds) == 0 {
		return
	}
	defer func() {
		if err := recover(); err != nil {
			glog.Infof("[extender]%d reserved release counts were not removed: %v\n", len(untakenCountIds), err)
		}
	}()
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`DELETE FROM network_extender_release_country WHERE count_id = ANY($1)`,
			untakenCountIds,
		))
	})
}

// Transaction-local view; the parent context and key map are immutable. In
// an admission (Transact) it writes nothing until the policy has decided, and
// then either the counts the decision needs and has none reserved for, and
// nothing of the device, or else the device's request and release rows and no
// count, never both.
type networkExtenderReleaseTx struct {
	*NetworkExtenderReleaseLedger
	tx server.PgTx

	// the counts the admission's earlier attempts reserved for the device, by
	// key; nil outside an admission
	reservedCountIds map[string][]server.Id
	// how many of them this attempt's releases take, by key
	takenCounts map[string]int
	// the last attempt refuses rather than reserve again
	last bool

	// what this attempt decided: the device's request and release rows, and
	// the counts its releases need that nothing reserved
	requests   []networkExtenderReleaseRequestRow
	releases   []networkExtenderReleaseRow
	unreserved []networkExtenderReleaseCountRow

	// what this attempt wrote: the counts it reserved, by key, or the
	// device's rows
	newCountIds map[string][]server.Id
	wroteDevice bool
}

// A request row, written by the attempt that writes the device's rows.
type networkExtenderReleaseRequestRow struct {
	identity    []byte
	vantage     string
	requestTime time.Time
}

// A release row, written by the attempt that writes the device's rows.
type networkExtenderReleaseRow struct {
	extenderId  server.Id
	identity    []byte
	epoch       uint64
	releaseTime time.Time
	counted     bool
}

// A count a release needs, written by an attempt that writes nothing of the
// device.
type networkExtenderReleaseCountRow struct {
	keyHex      string
	extenderId  server.Id
	countryCode string
	releaseTime time.Time
}

// Writes what the attempt decided: the counts it needs and has none reserved
// for, in their own transaction, or else the device's rows.
func (self *networkExtenderReleaseTx) write() {
	self.newCountIds = map[string][]server.Id{}
	if 0 < len(self.unreserved) {
		for _, count := range self.unreserved {
			var countId server.Id
			server.Raise(self.tx.QueryRow(
				self.ctx,
				`
					INSERT INTO network_extender_release_country (count_id, extender_id, country_code, release_day)
					VALUES (gen_random_uuid(), $1, $2, date_trunc('day', $3::timestamp))
					RETURNING count_id
				`,
				count.extenderId,
				count.countryCode,
				count.releaseTime.UTC(),
			).Scan(&countId))
			self.newCountIds[count.keyHex] = append(self.newCountIds[count.keyHex], countId)
		}
		return
	}
	for _, request := range self.requests {
		server.RaisePgResult(self.tx.Exec(
			self.ctx,
			`
				INSERT INTO network_extender_release_request (request_id, identity, vantage, request_time)
				VALUES ($1, $2, $3, $4)
			`,
			server.NewId(),
			request.identity,
			request.vantage,
			request.requestTime.UTC(),
		))
	}
	for _, release := range self.releases {
		server.RaisePgResult(self.tx.Exec(
			self.ctx,
			`
				INSERT INTO network_extender_release (release_id, extender_id, identity, country_code, epoch, release_time, counted)
				VALUES ($1, $2, $3, '', $4, $5, $6)
			`,
			server.NewId(),
			release.extenderId,
			release.identity,
			int64(release.epoch),
			release.releaseTime.UTC(),
			release.counted,
		))
	}
	self.wroteDevice = true
}

// Loads only the identity's bounded epoch disclosures for eligibility checks.
// Admission re-reads after acquiring its transaction locks.
func (self *NetworkExtenderReleaseLedger) IssuedKeyHexes(identity []byte, epoch uint64) ([]string, error) {
	var keyHexes []string
	server.Tx(self.ctx, func(tx server.PgTx) {
		view := &networkExtenderReleaseTx{NetworkExtenderReleaseLedger: self, tx: tx}
		keyHexes, _ = view.IssuedKeyHexes(identity, epoch)
	}, server.TxReadCommitted)
	return keyHexes, nil
}

// Reads every prior disclosure in the epoch, independent of current eligibility.
// An admission's last attempt refuses here, after its request is recorded and
// before anything is released, so it reserves no count.
func (self *networkExtenderReleaseTx) IssuedKeyHexes(identity []byte, epoch uint64) ([]string, error) {
	if self.last {
		return nil, errNetworkExtenderReleaseAdmissionUnsettled
	}
	keyHexes := []string{}
	result, err := self.tx.Query(self.ctx, `
		SELECT COALESCE(encode(network_extender.public_key, 'hex'), 'removed:' || network_extender_release.extender_id::varchar)
		FROM network_extender_release
		LEFT JOIN network_extender USING (extender_id)
		WHERE identity = $1 AND epoch = $2
		GROUP BY network_extender.public_key, network_extender_release.extender_id
		ORDER BY MIN(release_id::varchar)
	`, identity, int64(epoch))
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var keyHex string
			server.Raise(result.Scan(&keyHex))
			keyHexes = append(keyHexes, keyHex)
		}
	})
	return keyHexes, nil
}

// Counts rates after all shared admission locks have been acquired.
func (self *networkExtenderReleaseTx) RequestCounts(identity []byte, vantage string, since time.Time) (int, int) {
	identityCount := 0
	vantageCount := 0
	result, err := self.tx.Query(
		self.ctx,
		`
			SELECT
				(SELECT COUNT(*) FROM network_extender_release_request WHERE identity = $1 AND $3 <= request_time),
				(SELECT COUNT(*) FROM network_extender_release_request WHERE vantage = $2 AND $3 <= request_time)
			`,
		identity,
		vantage,
		since.UTC(),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&identityCount, &vantageCount))
		}
	})
	return identityCount, vantageCount
}

// Refused requests are written as admitted requests are, with the device's
// other rows, by the attempt that writes them (write).
func (self *networkExtenderReleaseTx) RecordRequest(identity []byte, vantage string, now time.Time) {
	self.requests = append(self.requests, networkExtenderReleaseRequestRow{
		identity:    slices.Clone(identity),
		vantage:     vantage,
		requestTime: now,
	})
}

// Whether identity $1 holds record $2 in the window that starts at $3: a
// release that counted it, counted to the end of its day as its country's
// count is, or a release the release before kept with its country, which that
// release counted.
const networkExtenderReleaseHeldSql = `
	SELECT 1
	FROM network_extender_release
	WHERE
		identity = $1 AND
		extender_id = $2 AND (
			(counted AND date_trunc('day', $3::timestamp) <= release_time) OR
			(country_code != '' AND $3 <= release_time)
		)
`

// Country reservations are read while every competing replica is excluded.
// An identity that holds the record in the window is no new client of it,
// wherever it asks from, and none is counted against it. For any other the
// count is the identities the record is counted for in the country, each
// once, in the country it was first given the record from in the window, and
// the identities the release before kept with the country. A day's count
// lasts to the day's end, so a release counts for the whole window, and up
// to a day more. The counts this admission reserved for the device are its
// own, not another identity's.
func (self *networkExtenderReleaseTx) ClientCount(keyHex string, countryCode string, identity []byte, since time.Time) int {
	extenderId, ok := self.extenderIds[strings.ToLower(keyHex)]
	if !ok {
		panic("release ledger is missing an extender key")
	}
	held := false
	count := 0
	server.Raise(self.tx.QueryRow(
		self.ctx,
		`
			SELECT
				EXISTS (`+networkExtenderReleaseHeldSql+`),
				(
					SELECT COUNT(*)
					FROM network_extender_release_country
					WHERE
						extender_id = $2 AND
						country_code = $4 AND
						date_trunc('day', $3::timestamp) <= release_day
				) + (
					SELECT COUNT(DISTINCT identity)
					FROM network_extender_release
					WHERE
						extender_id = $2 AND
						country_code = $4 AND
						country_code != '' AND
						identity != $1 AND
						$3 <= release_time
				)
			`,
		identity,
		extenderId,
		since.UTC(),
		countryCode,
	).Scan(&held, &count))
	if held {
		return 0
	}
	return max(count-len(self.reservedCountIds[strings.ToLower(keyHex)]), 0)
}

// A disclosed record is reserved before any replica may inspect the budget.
// The release keeps the identity and no country. An identity that does not
// hold the record in the window is counted for it by this release, in its
// country: the release is marked counted, and the country's count gains a
// row of the record, the country and the day, under a random id, which names
// no identity. The row is one an earlier attempt of the admission reserved,
// or one this attempt reserves in place of writing the release (Transact).
func (self *networkExtenderReleaseTx) RecordRelease(identity []byte, keyHex string, countryCode string, epoch uint64, now time.Time) {
	keyHex = strings.ToLower(keyHex)
	extenderId, ok := self.extenderIds[keyHex]
	if !ok {
		panic("release ledger is missing an extender key")
	}
	held := false
	server.Raise(self.tx.QueryRow(
		self.ctx,
		`SELECT EXISTS (`+networkExtenderReleaseHeldSql+`)`,
		identity,
		extenderId,
		now.Add(-NetworkExtenderReleaseClientWindow).UTC(),
	).Scan(&held))
	if !held {
		if self.takenCounts[keyHex] < len(self.reservedCountIds[keyHex]) {
			self.takenCounts[keyHex] += 1
		} else {
			self.unreserved = append(self.unreserved, networkExtenderReleaseCountRow{
				keyHex:      keyHex,
				extenderId:  extenderId,
				countryCode: countryCode,
				releaseTime: now,
			})
		}
	}
	self.releases = append(self.releases, networkExtenderReleaseRow{
		extenderId:  extenderId,
		identity:    slices.Clone(identity),
		epoch:       epoch,
		releaseTime: now,
		counted:     !held,
	})
}

// A client of `networkId`, as the operator's table knows it, for a test that makes
// block reports. Test only.
func Testing_CreateBlockReportClient(ctx context.Context, networkId server.Id) server.Id {
	clientId := server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		// a top-level client, its own subject (D-ACL-3)
		subjectColumn, subjectValue := NetworkClientAclSubjectInsert("$1")
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_client (client_id, network_id`+subjectColumn+`) VALUES ($1, $2`+subjectValue+`)`,
			clientId,
			networkId,
		))
	})
	return clientId
}

// Holds a block report between reading the extender's probe rows, which it
// keeps locked, and recording it. Test only, and never set in production.
var Testing_NetworkExtenderBlockReportBarrier func()

// Records that a client in a country could not reach an extender (R4), and
// whether it was recorded.
//
// A report is evidence of a block only while the operator's own probe reaches
// the extender (connect/EXTENDER-UPDATE2.md §1.3). It is not recorded while
// the extender has no active address, or while any active address's latest
// probe failed or is older than the probe window: then the extender is down,
// or partly down on a family the report cannot name, and the report describes
// that rather than a block. The tables keep only each address's latest probe,
// so a failed probe also sets aside every count made before it
// (DiscountNetworkExtenderBlockReports): a report sent between an outage's
// start and the first probe that saw it would otherwise count again once the
// extender answers.
//
// A report keeps nothing of its client (owner, 2026-12-12). A network is
// counted for a record once in the report window, in the country of its first
// report there, by the operator's own row for the report's client
// (network_client), and a report whose client that table does not hold counts
// for nothing. Which networks a record has counted is a key in Redis for each
// network and record for the report window, named by an HMAC under the release
// epoch's key (networkExtenderBlockReportFirst); the count is a row of the
// record, the country and the hour, under a random id, in
// network_extender_block_country, written in a transaction that writes nothing
// else. That transaction reads the probe rows under a share lock held until it
// commits: a failed probe that commits first refuses the count, and one that
// commits after waits for it, and its discount then sets the count aside.
func RecordNetworkExtenderBlockReport(
	ctx context.Context,
	extenderId server.Id,
	clientId server.Id,
	countryCode string,
	reportTime time.Time,
) (recorded bool) {
	settings := connect.DefaultExtenderBlockedStateSettings()
	probeWindow := settings.ProbeWindow
	countryCode = strings.ToLower(strings.TrimSpace(countryCode))
	var networkId server.Id
	networkKnown := false
	heldBefore := false
	server.Tx(ctx, func(tx server.PgTx) {
		recorded = false
		networkKnown = false
		heldBefore = false
		if !networkExtenderProbeReachesInTx(ctx, tx, extenderId, reportTime.Add(-probeWindow)) {
			return
		}
		recorded = true
		result, err := tx.Query(ctx, `SELECT network_id FROM network_client WHERE client_id = $1`, clientId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&networkId))
				networkKnown = true
			}
		})
		if networkKnown {
			// a report a release before this one kept counts the network
			// until the report window passes
			server.Raise(tx.QueryRow(
				ctx,
				`SELECT EXISTS (`+networkExtenderBlockReportHeldSql+`)`,
				extenderId,
				networkId,
				reportTime.Add(-settings.ReportWindow).UTC(),
			).Scan(&heldBefore))
		}
	}, server.TxReadCommitted)
	if !recorded || !networkKnown || heldBefore {
		return
	}
	if !networkExtenderBlockReportFirst(ctx, extenderId, networkId, reportTime, settings.ReportWindow) {
		return
	}
	server.Tx(ctx, func(tx server.PgTx) {
		if !networkExtenderProbeReachesInTx(ctx, tx, extenderId, reportTime.Add(-probeWindow)) {
			return
		}
		if Testing_NetworkExtenderBlockReportBarrier != nil {
			Testing_NetworkExtenderBlockReportBarrier()
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO network_extender_block_country (count_id, extender_id, country_code, report_hour)
			VALUES (gen_random_uuid(), $1, $2, date_trunc('hour', $3::timestamp))
			`,
			extenderId,
			countryCode,
			reportTime.UTC(),
		))
	}, server.TxReadCommitted)
	return
}

// The name of a record's discount generation in Redis: a failed probe sets
// aside the counts made before it and advances it, so the networks it set
// aside are counted again by their next reports.
func networkExtenderBlockReportGenerationName(extenderId server.Id) string {
	return "{extender_block_generation}" + extenderId.String()
}

func networkExtenderBlockReportGeneration(ctx context.Context, extenderId server.Id) (generation int64) {
	server.Redis(ctx, func(r server.RedisClient) {
		value, err := r.Get(ctx, networkExtenderBlockReportGenerationName(extenderId)).Int64()
		if errors.Is(err, redis.Nil) {
			generation = 0
			return
		}
		server.Raise(err)
		generation = value
	})
	return
}

// Whether this is the network's first report of the record in the report
// window, which is the one that counts it: a Redis key for the network, the
// record and its discount generation, named by an HMAC under the release
// epoch's key and set if absent for the report window. The key of the epoch
// before is looked up too, which is kept a day past its epoch, so a report
// near an epoch's start does not count a network the epoch before counted.
func networkExtenderBlockReportFirst(ctx context.Context, extenderId server.Id, networkId server.Id, reportTime time.Time, reportWindow time.Duration) (first bool) {
	epochTimeout := connect.ExtenderReleaseEpochTimeout
	epoch := connect.ExtenderEpoch(reportTime, epochTimeout)
	value := slices.Concat(
		networkId.Bytes(),
		extenderId.Bytes(),
		binary.BigEndian.AppendUint64(nil, uint64(networkExtenderBlockReportGeneration(ctx, extenderId))),
	)
	epochKey := ExtenderReleaseEpochKey(ctx, epoch, epochTimeout)
	if epochKey == nil {
		return false
	}
	name := extenderReleaseCountName(epochKey, "block_report", value)
	previousName := ""
	if 0 < epoch {
		if previousKey := ExtenderReleaseEpochKeyIfAny(ctx, epoch-1); previousKey != nil {
			previousName = extenderReleaseCountName(previousKey, "block_report", value)
		}
	}
	server.Redis(ctx, func(r server.RedisClient) {
		first = false
		if previousName != "" {
			exists, err := r.Exists(ctx, previousName).Result()
			server.Raise(err)
			if 0 < exists {
				return
			}
		}
		set, err := r.SetNX(ctx, name, "1", reportWindow).Result()
		server.Raise(err)
		first = set
	})
	return
}

// Whether the operator's probe reaches the extender now, by the rows it keeps:
// it has an active address, and every active address's latest probe succeeded
// at or after `since`. The rows are read under a share lock held until `tx`
// ends, so a probe result that would change them waits for it.
func networkExtenderProbeReachesInTx(ctx context.Context, tx server.PgTx, extenderId server.Id, since time.Time) bool {
	activeAddressCount := 0
	reachedAddressCount := 0
	result, err := tx.Query(
		ctx,
		`
		SELECT
			COUNT(*),
			COUNT(*) FILTER (WHERE
				probe.consecutive_probe_failures = 0 AND
				$2 <= probe.last_probe_success_time
			)
		FROM (
			SELECT consecutive_probe_failures, last_probe_success_time
			FROM network_extender_address
			WHERE extender_id = $1 AND active
			FOR SHARE
		) AS probe
		`,
		extenderId,
		since.UTC(),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&activeAddressCount, &reachedAddressCount))
		}
	})
	return 0 < activeAddressCount && reachedAddressCount == activeAddressCount
}

// Whether network $2 reported record $1 in the window that starts at $3: a
// report that counted it, counted from the start of its hour as its country's
// count is, or a report the release before kept with its country, which that
// release counted.
const networkExtenderBlockReportHeldSql = `
	SELECT 1
	FROM network_extender_block_report
	INNER JOIN network_client ON network_client.client_id = network_extender_block_report.client_id
	WHERE
		network_extender_block_report.extender_id = $1 AND
		network_client.network_id = $2 AND (
			(network_extender_block_report.counted AND $3 <= date_trunc('hour', network_extender_block_report.report_time)) OR
			(network_extender_block_report.country_code != '' AND $3 <= network_extender_block_report.report_time)
		)
`

// The networks that reported a record in country $2 since $3, the record
// named by `extenderIdSql`: the networks counted there, each in the country
// of its first report of the record in the window, from the start of its
// hour, and the networks the release before kept with the country.
func networkExtenderBlockReportCountSql(extenderIdSql string) string {
	return `(
		(
			SELECT COUNT(*)
			FROM network_extender_block_country
			WHERE
				network_extender_block_country.extender_id = ` + extenderIdSql + ` AND
				network_extender_block_country.country_code = $2 AND
				$3 <= network_extender_block_country.report_hour
		) + (
			SELECT COUNT(DISTINCT network_client.network_id)
			FROM network_extender_block_report
			INNER JOIN network_client ON network_client.client_id = network_extender_block_report.client_id
			WHERE
				network_extender_block_report.extender_id = ` + extenderIdSql + ` AND
				network_extender_block_report.country_code = $2 AND
				network_extender_block_report.country_code != '' AND
				$3 <= network_extender_block_report.report_time
		)
	)`
}

// Sets aside the block reports against an extender made at or before
// `failureTime`, when the operator's probe failed on one of its active
// addresses (connect/EXTENDER-UPDATE2.md §1.3; the reference rule is
// connect.ExtenderBlockedState.ProbeFailed). They describe the outage that
// probe found rather than a block, so none of them counts toward a block once
// the extender answers again, in any country. Reports are refused while the
// probe fails (RecordNetworkExtenderBlockReport), so what this removes is what
// was said before the probe saw the outage. The probe task calls it after the
// failed result commits, at the time it does so, so every report that result
// did not refuse is already visible here. Returns how many counts were set
// aside: the country's counts, and the reports a release before receipts kept
// with their country.
//
// A country's count keeps the hour, not the report, so the counts of every
// hour up to the failure's go with them. A count made after the failure in the
// failure's hour, which only a later success lets in, goes with them too, and
// its network is counted again by its next report, which errs toward no
// block. The record's discount generation advances once the counts are gone
// (networkExtenderBlockReportGenerationName), so every network it set aside is
// counted again by its next report; the reports a release before receipts
// kept are set aside as they were.
func DiscountNetworkExtenderBlockReports(
	ctx context.Context,
	extenderId server.Id,
	failureTime time.Time,
) (discountedCount int64) {
	server.Tx(ctx, func(tx server.PgTx) {
		discountedCount = 0
		var keptCount int64
		server.Raise(tx.QueryRow(
			ctx,
			`
			WITH removed AS (
				DELETE FROM network_extender_block_report
				WHERE extender_id = $1 AND report_time <= $2
				RETURNING country_code
			)
			SELECT COUNT(*) FROM removed WHERE country_code != ''
			`,
			extenderId,
			failureTime.UTC(),
		).Scan(&keptCount))
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
			DELETE FROM network_extender_block_country
			WHERE extender_id = $1 AND report_hour <= $2
			`,
			extenderId,
			failureTime.UTC(),
		))
		discountedCount = keptCount + tag.RowsAffected()
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE network_extender_block_report
			SET counted = false
			WHERE extender_id = $1 AND counted AND date_trunc('hour', report_time) <= $2
			`,
			extenderId,
			failureTime.UTC(),
		))
	}, server.TxReadCommitted)
	// after the counts are gone, so a report that finds the new generation
	// is never set aside by this discount. A failure keeps the networks it
	// set aside counted until their keys expire, which errs toward no block,
	// and does not fail the discount, which has committed.
	func() {
		defer func() {
			if err := recover(); err != nil {
				glog.Infof("[extender]block report generation not advanced: %v\n", err)
			}
		}()
		server.Redis(ctx, func(r server.RedisClient) {
			name := networkExtenderBlockReportGenerationName(extenderId)
			_, err := r.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				pipe.Incr(ctx, name)
				pipe.Expire(ctx, name, connect.DefaultExtenderBlockedStateSettings().ReportWindow+time.Hour)
				return nil
			})
			server.Raise(err)
		})
	}()
	return
}

// Whether an extender is blocked in a country at `now` (R4,
// connect.ExtenderBlockedState's rule over the tables): at least
// `reportThreshold` distinct networks there reported it since the report
// window began, and the operator's own probe reaches the extender now: it has
// an active address, and every active address's latest probe succeeded
// within the probe window (connect/EXTENDER-UPDATE2.md §1.3). An extender that
// is down, or failing on one of its families, is not blocked, however many
// report it.
//
// A network counts once however many of its clients report, so one account's
// devices behind one firewall cannot block a record for a whole country. The
// network is network_client's row for the client id of the report's verified
// token, never anything the request says, read when the report is recorded
// (RecordNetworkExtenderBlockReport): a report whose client the table did not
// hold counts for nothing. A country's count keeps no client, so a network
// counted for a record in one country is not counted again in another within
// the report window, and a report whose client is reaped after it counts
// still counts until the window passes. A count lasts the window from the
// start of its hour, up to an hour less than its report, which errs toward
// no block.
func NetworkExtenderBlockedInCountry(
	ctx context.Context,
	extenderId server.Id,
	countryCode string,
	reportThreshold int,
	reportWindow time.Duration,
	probeWindow time.Duration,
	now time.Time,
) bool {
	blocked := false
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				`+networkExtenderBlockReportCountSql("$1")+`,
				(
					SELECT COUNT(*)
					FROM network_extender_address
					WHERE extender_id = $1 AND active
				),
				(
					SELECT COUNT(*)
					FROM network_extender_address
					WHERE
						extender_id = $1 AND
						active AND
						consecutive_probe_failures = 0 AND
						$4 <= last_probe_success_time
				)
			`,
			extenderId,
			strings.ToLower(strings.TrimSpace(countryCode)),
			now.Add(-reportWindow).UTC(),
			now.Add(-probeWindow).UTC(),
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var reportingNetworkCount int
				var activeAddressCount int
				var reachedAddressCount int
				server.Raise(result.Scan(&reportingNetworkCount, &activeAddressCount, &reachedAddressCount))
				blocked = reportThreshold <= reportingNetworkCount &&
					0 < activeAddressCount &&
					reachedAddressCount == activeAddressCount
			}
		})
	})
	return blocked
}

// The blocked source a release reads (connect.ExtenderReleaseBlockedSource):
// NetworkExtenderBlockedInCountry by key, under the blocked-state defaults.
type NetworkExtenderBlockedSource struct {
	ctx         context.Context
	extenderIds map[string]server.Id
	settings    *connect.ExtenderBlockedStateSettings
}

func NewNetworkExtenderBlockedSource(
	ctx context.Context,
	extenderIds map[string]server.Id,
	settings *connect.ExtenderBlockedStateSettings,
) *NetworkExtenderBlockedSource {
	if settings == nil {
		settings = connect.DefaultExtenderBlockedStateSettings()
	}
	return &NetworkExtenderBlockedSource{
		ctx:         ctx,
		extenderIds: extenderIds,
		settings:    settings,
	}
}

func (self *NetworkExtenderBlockedSource) Blocked(keyHex string, countryCode string) bool {
	extenderId, ok := self.extenderIds[strings.ToLower(keyHex)]
	if !ok {
		return false
	}
	return NetworkExtenderBlockedInCountry(
		self.ctx,
		extenderId,
		countryCode,
		self.settings.ReportThreshold,
		self.settings.ReportWindow,
		self.settings.ProbeWindow,
		server.NowUtc(),
	)
}

// Loads one partition's blocked flags in one database round trip, outside the
// admission transaction, under NetworkExtenderBlockedInCountry's rule. Unknown
// or removed records have no live blocked flag.
func (self *NetworkExtenderBlockedSource) BlockedKeys(keyHexes []string, countryCode string) map[string]bool {
	keyHexesById := map[server.Id]string{}
	extenderIds := []server.Id{}
	for _, keyHex := range keyHexes {
		if id, ok := self.extenderIds[strings.ToLower(keyHex)]; ok {
			if _, seen := keyHexesById[id]; !seen {
				extenderIds = append(extenderIds, id)
			}
			keyHexesById[id] = strings.ToLower(keyHex)
		}
	}
	blocked := map[string]bool{}
	if len(extenderIds) == 0 {
		return blocked
	}
	now := server.NowUtc()
	server.Db(self.ctx, func(conn server.PgConn) {
		result, err := conn.Query(self.ctx, `
			SELECT candidate.extender_id
			FROM unnest($1::uuid[]) AS candidate(extender_id)
			WHERE `+networkExtenderBlockReportCountSql("candidate.extender_id")+` >= $4 AND EXISTS (
				SELECT 1 FROM network_extender_address
				WHERE extender_id = candidate.extender_id AND active
			) AND NOT EXISTS (
				SELECT 1 FROM network_extender_address
				WHERE extender_id = candidate.extender_id AND active AND (
					consecutive_probe_failures != 0 OR
					last_probe_success_time IS NULL OR
					last_probe_success_time < $5
				)
			)
		`, extenderIds, strings.ToLower(strings.TrimSpace(countryCode)), now.Add(-self.settings.ReportWindow).UTC(),
			self.settings.ReportThreshold, now.Add(-self.settings.ProbeWindow).UTC())
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var id server.Id
				server.Raise(result.Scan(&id))
				blocked[keyHexesById[id]] = true
			}
		})
	})
	return blocked
}

// Each table of the ledger is kept as long as its reader counts it, and no
// longer: a row that names a client (an identity, with its vantage, or a
// client) is kept only for the window it is counted in, like the rate limits
// (owner, 2026-12-10), and a country's count, which names none, as long. The
// sweep that cuts them runs hourly (taskworker RemoveOldExtenderLatencies), so
// a row is gone at most an hour past its cut.

// A release, and a country's count of one, is counted to the end of its day
// over the client window, so a day past the window no reader counts it. A
// release keeps its identity and no country: the epoch's disclosures are read
// by identity (IssuedKeyHexes), and so is whether an identity holds a record
// (ClientCount); a country's count keeps no identity.
const NetworkExtenderReleaseRetention = NetworkExtenderReleaseClientWindow + 24*time.Hour

// Past a window's end a row is kept this much longer, for the clocks of the
// api that counts it and the worker that cuts it.
const networkExtenderLedgerRetentionMargin = time.Minute

// A request (an identity and its vantage, an asn or an address prefix) is
// counted over the request window (connect.ExtenderReleaseRequestWindow, an
// hour), and kept no longer.
const NetworkExtenderReleaseRequestRetention = connect.ExtenderReleaseRequestWindow + networkExtenderLedgerRetentionMargin

// A block report (a client, and no country) and a country's count of one (the
// country, and no client) are counted over the blocked state's report window
// (connect.DefaultExtenderBlockedStateSettings, a day, which the release's
// blocked source reads with), a count from the start of its hour, and kept no
// longer.
func NetworkExtenderBlockReportRetention() time.Duration {
	return connect.DefaultExtenderBlockedStateSettings().ReportWindow + networkExtenderLedgerRetentionMargin
}

// Each ledger row is keyed by a time-ordered id (server.NewId), so its expired
// rows are a range of the primary key; the request table has no index that
// leads with its time. A country's count is keyed by a random id, which tells
// nothing of when it was written, so its rows are cut along its time's index.
var (
	networkExtenderReleaseRequestRetention = newTimeOrderedRetention(RetentionTableNetworkExtenderReleaseRequest, "request_id", "request_time")
	networkExtenderReleaseRowRetention     = newTimeOrderedRetention(RetentionTableNetworkExtenderRelease, "release_id", "release_time")
	networkExtenderBlockReportRowRetention = newTimeOrderedRetention(RetentionTableNetworkExtenderBlockReport, "report_id", "report_time")
	networkExtenderReleaseCountryRetention = newIndexedRetention(RetentionTableNetworkExtenderReleaseCountry, "count_id", "release_day")
	networkExtenderBlockCountryRetention   = newIndexedRetention(RetentionTableNetworkExtenderBlockCountry, "count_id", "report_hour")
)

// Drops the request, release, report and count rows past their tables'
// retentions from `now`, which the extender latency sweep runs hourly: oldest
// first, in bounded batches, each table for at most retentionRunBudget. Since
// receipts (owner, 2026-12-12) it also drops the release rows of every epoch
// before the current one, which only a device's first release with receipts
// reads (GetNetworkExtenderReleaseLink), and the epoch keys past their time.
func RemoveExpiredNetworkExtenderReleases(ctx context.Context, now time.Time) (removedCount int64) {
	removedCount += removeNetworkExtenderReleasesBeforeTheEpoch(ctx, now, connect.ExtenderReleaseEpochTimeout)
	removedCount += RemoveExpiredExtenderReleaseEpochKeys(ctx, now)
	for _, cut := range []struct {
		removeBefore func(ctx context.Context, minTime time.Time, batchSize int, deadline time.Time) (int64, bool)
		keep         time.Duration
	}{
		{networkExtenderReleaseRequestRetention.RemoveBefore, NetworkExtenderReleaseRequestRetention},
		{networkExtenderReleaseRowRetention.RemoveBefore, NetworkExtenderReleaseRetention},
		{networkExtenderReleaseCountryRetention.RemoveBefore, NetworkExtenderReleaseRetention},
		{networkExtenderBlockReportRowRetention.RemoveBefore, NetworkExtenderBlockReportRetention()},
		{networkExtenderBlockCountryRetention.RemoveBefore, NetworkExtenderBlockReportRetention()},
	} {
		count, _ := cut.removeBefore(ctx, now.Add(-cut.keep), retentionBatchSize, time.Now().Add(retentionRunBudget))
		removedCount += count
	}
	return
}

// The key map the ledger and the blocked source are built over: hex key to
// extender id, lower case.
func NetworkExtenderIdsByKeyHex(extenders []*NetworkExtenderWithAddresses) map[string]server.Id {
	extenderIds := map[string]server.Id{}
	for _, extender := range extenders {
		extenderIds[hex.EncodeToString(extender.Extender.PublicKey)] = extender.Extender.ExtenderId
	}
	return extenderIds
}
