package model

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The operator side of the extender directory (connect/EXTENDER.md C1 to C4).
//
// Three tables hold everything the operator knows about an extender:
//
//   - network_extender is one activated identity key, its ports and the
//     country it was last activated from. It is active while at least one of
//     its addresses is; revoke_time is set when the last one is lost.
//   - network_extender_address is one family the extender was probed on. The
//     uptime probes write only here until an address runs out of attempts.
//   - network_extender_publish is the outbound queue of signed records and
//     revocations. Nothing here publishes; the gossip service drains it
//     (C6, phase 5b).
//
// Signing lives in the caller, not here: this package holds no keys. A write
// that must publish takes a signer callback which runs inside the writing
// transaction, so what is signed is exactly the row set that was stored and
// the two can never disagree. A signer may run more than once, since the
// transaction may be retried.
//
// Timestamps are naive columns holding utc, as everywhere else in this schema.

// Kinds of a publish row. The message is a serialized
// protocol.ExtenderGossipMessage either way.
const (
	NetworkExtenderPublishKindRecord     = 1
	NetworkExtenderPublishKindRevocation = 2
)

// One activated extender identity.
type NetworkExtender struct {
	ExtenderId      server.Id
	NetworkId       server.Id
	ClientId        server.Id
	PublicKey       []byte
	CreateTime      time.Time
	TcpPort         int
	UdpPort         int
	DnsPort         int
	DnsTld          string
	CountryCode     string
	Active          bool
	RevokeTime      *time.Time
	RecordIssueTime *time.Time
	// The location the extender was last activated from (M1), resolved from
	// the activating address. Null until the extender's first activation after
	// the columns existed, and the city and the region are null for a
	// country-only lookup.
	LocationId        *server.Id
	CityLocationId    *server.Id
	RegionLocationId  *server.Id
	CountryLocationId *server.Id
	// The country of the extender's derived location (connect/GEOMAP.md §6),
	// lower case, or empty while it has none. Read where a record is signed,
	// and nowhere else: the columns above stay where the extender activated
	// from, which is its genesis.
	DerivedCountryCode string
	// The directory tier the extender is signed into (connect/EXTENDER.md
	// R1): connect.ExtenderDirectoryTierOpen, which the open channels carry,
	// or connect.ExtenderDirectoryTierGated, which only a release does.
	DirectoryTier int
	// The one channel this extender is published on as a canary (R4):
	// connect.ExtenderChannelDns or connect.ExtenderChannelGated, empty for
	// an extender that is no canary. A canary is never dripped and never in
	// an activation's bootstrap, whatever its tier.
	CanaryChannel string
	// The latest expiry of the extender's live measurement certificates whose
	// name is published, nil while it holds none (lag.dev/PLAN.md C8, C10).
	// Read where a record is signed, in the signing transaction, so the
	// record's MeasurementId -- the extender's 16-byte id, or empty --
	// describes the same state the record does, and is never set before the
	// name resolves.
	MeasurementCertNotAfter *time.Time
	// The camouflage key the extender's records carry (connect/EXTENDER.md P6,
	// EXTENDER-UPDATE2 §3, phase 14b): the X25519 key its latest passing
	// activation posted, nil when it posted none. A reader returns the key
	// only while the network that posted it still holds the identity key, so
	// a key never follows an identity to another network, whatever moved the
	// row. RecordRealityPublicKey is what a record signs.
	RealityPublicKey []byte
}

// The size of the camouflage key a record carries, an X25519 public key.
const networkExtenderRealityPublicKeySize = 32

// RecordRealityPublicKey is the camouflage key a record of the extender carries
// (phase 14b): the stored key when it is an X25519 key's size, else nil, so a
// record never carries a malformed key. The slice is the caller's.
func (self *NetworkExtender) RecordRealityPublicKey() []byte {
	if len(self.RealityPublicKey) != networkExtenderRealityPublicKeySize {
		return nil
	}
	return slices.Clone(self.RealityPublicKey)
}

// Whether the extender may be carried by an open channel at all (R1, R4):
// the open tier and no canary. The drip, the activation bootstrap and the
// dns fill read this; a dns canary is placed in its own region's sets by the
// dns sampler and nowhere else.
func (self *NetworkExtender) OpenChannelPublishable() bool {
	return self.DirectoryTier == connect.ExtenderDirectoryTierOpen && self.CanaryChannel == ""
}

// The country the extender's signed record carries (connect/GEOMAP.md §6):
// the country of its derived location while it has one, which its own pings
// placed it in, else the country it last activated from. The record's
// continent follows the same country.
func (self *NetworkExtender) RecordCountryCode() string {
	if self.DerivedCountryCode != "" {
		return self.DerivedCountryCode
	}
	return self.CountryCode
}

// One family an extender was activated and is probed on. DnsPorts are the dns
// carrier ports this address answered on (L2), ascending; empty when the dns
// carrier was not offered.
//
// TcpPort and UdpPort are the carrier ports this address's own activation was
// probed on (connect/EXTENDER.md S10): a router's mapping forwards one
// family's carriers on ports it picks while the other family answers on the
// bound ones, so they may differ from the extender's, which are its latest
// activation's. 0 for an address activated before they were kept, which is on
// the extender's.
type NetworkExtenderAddress struct {
	ExtenderId               server.Id
	IpVersion                int
	Ip                       netip.Addr
	Carriers                 []string
	DnsPorts                 []int
	ActivateTime             time.Time
	LastProbeTime            *time.Time
	LastProbeSuccessTime     *time.Time
	ConsecutiveProbeFailures int
	Active                   bool
	LastPublishTime          *time.Time
	TcpPort                  int
	UdpPort                  int
}

// The tcp port this address is dialed on (connect/EXTENDER.md S10): its own,
// or the extender's for an address activated before its own was kept.
func (self *NetworkExtenderAddress) DialTcpPort(extender *NetworkExtender) int {
	if 0 < self.TcpPort {
		return self.TcpPort
	}
	return extender.TcpPort
}

// The udp port this address is dialed on, as DialTcpPort.
func (self *NetworkExtenderAddress) DialUdpPort(extender *NetworkExtender) int {
	if 0 < self.UdpPort {
		return self.UdpPort
	}
	return extender.UdpPort
}

// One queued gossip message.
type NetworkExtenderPublish struct {
	PublishId     server.Id
	ExtenderId    server.Id
	Kind          int
	Message       []byte
	CreateTime    time.Time
	PublishedTime *time.Time
}

// An extender together with the addresses a caller asked about, which is
// always the active ones unless a Testing_ reader says otherwise.
type NetworkExtenderWithAddresses struct {
	Extender  *NetworkExtender
	Addresses []*NetworkExtenderAddress
}

// The extender fields one uptime probe needs, flattened per address so the
// task can spread addresses over its workers without regrouping (C3). TcpPort
// is the address's own (NetworkExtenderAddress.DialTcpPort).
type NetworkExtenderProbeTarget struct {
	ExtenderId server.Id
	// the network that activated the extender, which a pass judges its
	// failures by: one network's extenders share an operator, and often one
	// outage
	NetworkId server.Id
	// the client the extender's device is reachable under on the exchange,
	// the one that activated it last, which is where an address accepted on
	// the webrtc carrier is probed (C2a, C3; connect/EXTENDER.md S8)
	ClientId  server.Id
	PublicKey []byte
	TcpPort   int
	DnsTld    string
	IpVersion int
	Ip        netip.Addr
	Carriers  []string
	// the camouflage key the extender's records carry (phase 14b), which the
	// probe fronts its camouflaged attempt with, so a splicing extender
	// passes; nil when its records carry none
	RealityPublicKey []byte
}

// One address the geo dns sets are sampled from (C5), flattened the same way
// as a probe target: the family decides which record type an address can
// appear in, and the country decides which continent set it is local to. The
// key is what the sampler partitions by (R2), the tier and the canary channel
// decide whether and where the address may appear at all (R1, R4).
type NetworkExtenderDnsAddress struct {
	ExtenderId server.Id
	// the network that activated the extender, which a sample holds a quota
	// of (ExtenderSampleSettings)
	NetworkId     server.Id
	PublicKey     []byte
	IpVersion     int
	Ip            netip.Addr
	CountryCode   string
	DirectoryTier int
	CanaryChannel string
	// when the extender's identity was first activated, which a re-activation
	// keeps: where the stable extenders cannot fill a sample, the oldest
	// identity is taken first
	CreateTime time.Time
	// whether a sample takes this address only once the stable ones cannot
	// fill it (ExtenderSampleSettings.StableTimeout): its extender's identity
	// was created, or last revoked, after the reader's stableBefore, or the
	// address failed its latest uptime probe (C3). The zero value is stable.
	Unstable bool
}

// GetActiveNetworkExtenderForRecord loads what a record of one extender is
// built from: the extender and its active addresses. Nil when the extender is
// gone, inactive, or has no active address, which are the states nothing
// should be signing for.
//
// Read only. The drip's PublishNetworkExtenderRecord loads the same two things
// and then writes a publish row; the dns publisher signs the same record shape
// for a TXT set every tick and must not leave a row behind each time.
func GetActiveNetworkExtenderForRecord(
	ctx context.Context,
	extenderId server.Id,
) (*NetworkExtender, []*NetworkExtenderAddress) {
	var extender *NetworkExtender
	var addresses []*NetworkExtenderAddress
	server.Tx(ctx, func(tx server.PgTx) {
		extender = getNetworkExtenderInTx(ctx, tx, extenderId)
		if extender == nil || !extender.Active {
			extender = nil
			return
		}
		addresses = getActiveNetworkExtenderAddressesInTx(ctx, tx, extenderId)
		if len(addresses) == 0 {
			extender = nil
			addresses = nil
			return
		}
		extender.DerivedCountryCode = derivedCountryCodeInTx(ctx, tx, extenderId)
		extender.MeasurementCertNotAfter = networkExtenderMeasurementCertNotAfterInTx(ctx, tx, extenderId)
	})
	return extender, addresses
}

// Builds the serialized gossip message of a record. issueTime is the time the
// row set was written, which the body must carry so a record is never newer
// than the state it describes.
type NetworkExtenderRecordSigner func(
	extender *NetworkExtender,
	addresses []*NetworkExtenderAddress,
	issueTime time.Time,
) ([]byte, error)

// Builds the serialized gossip message of a revocation.
type NetworkExtenderRevocationSigner func(
	extender *NetworkExtender,
	issueTime time.Time,
) ([]byte, error)

// What one activation asks to be stored (C2). The caller has already probed
// the address, so nothing here is checked again.
type NetworkExtenderActivation struct {
	NetworkId   server.Id
	ClientId    server.Id
	PublicKey   []byte
	TcpPort     int
	UdpPort     int
	DnsPort     int
	DnsTld      string
	CountryCode string
	IpVersion   int
	Ip          netip.Addr
	Carriers    []string
	// the dns ports that passed their probe on this address (L2)
	DnsPorts []int
	// the directory tier the activation is signed into (connect/EXTENDER.md
	// R1), decided by the caller from the operator's policy
	DirectoryTier int
	// whether the operator's volunteer share selects this key for the gated
	// tier (connect/EXTENDER.md R1, owner 2026-12-12). It applies only to an
	// activation the policy left open, and the store decides with what it
	// holds (volunteerGatedTierInTx): a key it holds keeps its tier, and a new
	// key is gated only on an address no open record ever listed, from a
	// build that keeps a gated record off every open channel
	// (VolunteerGatedBuild)
	VolunteerGated bool
	// whether the activating build keeps a gated record, its own included,
	// off every open channel. The caller reads it from the activation: a build
	// that names its run does (connect/EXTENDER.md G3, R1)
	VolunteerGatedBuild bool
	// the accuracy radius in km of the lookup that placed the activating
	// address, the extender's genesis confidence (connect/GEOMAP.md §5.1),
	// kept on the directory row beside the place it qualifies; nil when the
	// lookup gave none. The history row keeps the country alone
	// (insertNetworkExtenderActivationInTx).
	AccuracyKm *float32
	// the run of the extender process that sent the activation
	// (connect/EXTENDER.md G3), kept on the history row: its id, when the
	// process started, and how the run before it ended. Each is nil when the
	// extender sent none or the caller dropped it as malformed.
	RunId        *string
	RunStartTime *time.Time
	PreviousExit *string
	// the location the activating address resolved to (M1), already created in
	// the location table by the caller. Each field is nil when the lookup did
	// not reach that granularity; all four nil is a lookup that failed, which
	// must still store the activation.
	LocationId        *server.Id
	CityLocationId    *server.Id
	RegionLocationId  *server.Id
	CountryLocationId *server.Id
	// the camouflage key the activation posted (connect/EXTENDER.md P6, phase
	// 14b), parsed and checked by the caller, or nil for none. A passing
	// activation stores it, with the activating network as the network that
	// posted it, and nil clears a stored key, so the records carry what the
	// extender's latest passing activation asked for.
	RealityPublicKey []byte
}

// WithLocation stores the location the activating address resolved to (M1),
// which the caller has already passed through CreateLocation so every id it
// carries names a row. A nil location, and any level the lookup did not reach,
// leaves the matching id null: the four ids are a refinement of the country
// code, never a precondition of storing the activation.
//
// CreateLocation degrades a location it cannot name all the way to the country
// (an unnamed city resolves at region granularity, an unnamed region at
// country granularity) and leaves the finer ids zero when it does, so the zero
// id, not the location type, is what decides which columns are written.
func (self *NetworkExtenderActivation) WithLocation(
	location *Location,
) *NetworkExtenderActivation {
	if location == nil {
		return self
	}
	id := func(locationId server.Id) *server.Id {
		if locationId == (server.Id{}) {
			return nil
		}
		return &locationId
	}
	self.LocationId = id(location.LocationId)
	self.CityLocationId = id(location.CityLocationId)
	self.RegionLocationId = id(location.RegionLocationId)
	self.CountryLocationId = id(location.CountryLocationId)
	return self
}

// The wire form of a carrier list, which the column holds as one
// comma-separated value. Blanks are dropped and the caller's order is kept,
// since it is the order the extender reported its carriers in.
func joinExtenderCarriers(carriers []string) string {
	kept := []string{}
	for _, carrier := range carriers {
		carrier = strings.TrimSpace(carrier)
		if carrier == "" || slices.Contains(kept, carrier) {
			continue
		}
		kept = append(kept, carrier)
	}
	return strings.Join(kept, ",")
}

// Whether an address with these carriers can be a client's first contact
// (connect/EXTENDER.md S8): it serves a socket carrier, tcp, quic or dns. An
// address accepted on the webrtc carrier alone cannot be, since the carrier
// signals through the dialer's own exchange connection, so it is published
// in the records a connected client reads (the drip, the feed) and never in
// what a client reaches the operator by: the geo dns sets, the seed cohort,
// an activation's bootstrap.
func ExtenderAddressFirstContact(carriers []string) bool {
	for _, carrier := range carriers {
		switch carrier {
		case connect.ExtenderCarrierTcp, connect.ExtenderCarrierQuic, connect.ExtenderCarrierDns:
			return true
		}
	}
	return false
}

// Whether an address with these carriers is reached over the webrtc carrier
// alone: it lists webrtc and can be no first contact
// (ExtenderAddressFirstContact). A client reaches such an address only by
// signaling the extender through a connection of its own to the platform, so a
// caller on it is a relay only while its client holds one elsewhere
// (ConnectNetworkClientWithIpFamily). An address that lists no carrier at all
// is judged by tcp, as every address was before webrtc, and is not one.
func ExtenderAddressSignaledOnly(carriers []string) bool {
	return slices.Contains(carriers, connect.ExtenderCarrierWebRtc) && !ExtenderAddressFirstContact(carriers)
}

// The carriers column of an address that can be a first contact, as a
// postgres regular expression: one of its comma-separated carriers is tcp,
// quic or dns (ExtenderAddressFirstContact).
var extenderFirstContactCarriersPattern = fmt.Sprintf(
	"(^|,)(%s|%s|%s)(,|$)",
	connect.ExtenderCarrierTcp,
	connect.ExtenderCarrierQuic,
	connect.ExtenderCarrierDns,
)

// Whether an address with these carriers was accepted on the webrtc carrier
// without tcp (connect/EXTENDER.md S8): it lists webrtc, which the activation
// tests only where the tcp path failed or was not offered, and not tcp. Such
// an address is probed for uptime over webrtc, and the operator caps how many
// there are (controller ExtenderActivateSettings.MaxWebRtcOnlyAddresses).
func ExtenderAddressWebRtcOnly(carriers []string) bool {
	return slices.Contains(carriers, connect.ExtenderCarrierWebRtc) &&
		!slices.Contains(carriers, connect.ExtenderCarrierTcp)
}

// The carriers column of an address that lists webrtc, and of one that lists
// tcp, as postgres regular expressions over its comma-separated carriers
// (ExtenderAddressWebRtcOnly).
var (
	extenderWebRtcCarriersPattern = fmt.Sprintf("(^|,)%s(,|$)", connect.ExtenderCarrierWebRtc)
	extenderTcpCarriersPattern    = fmt.Sprintf("(^|,)%s(,|$)", connect.ExtenderCarrierTcp)
)

// How many active extenders hold an active address accepted on the webrtc
// carrier without tcp (ExtenderAddressWebRtcOnly), each once however many
// such addresses it has: the population beside the activation's cap, which
// counts their addresses (CountActiveWebRtcOnlyNetworkExtenderAddresses).
func CountActiveWebRtcOnlyNetworkExtenders(ctx context.Context) int {
	count := 0
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT COUNT(DISTINCT network_extender.extender_id)
			FROM network_extender
			INNER JOIN network_extender_address ON
				network_extender_address.extender_id = network_extender.extender_id AND
				network_extender_address.active
			WHERE
				network_extender.active AND
				network_extender_address.carriers ~ $1 AND
				network_extender_address.carriers !~ $2
			`,
			extenderWebRtcCarriersPattern,
			extenderTcpCarriersPattern,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&count))
			}
		})
	})
	return count
}

// How many active addresses of active extenders are accepted on the webrtc
// carrier without tcp (ExtenderAddressWebRtcOnly), which the activation's cap
// compares with its bound before it runs a webrtc test (controller
// ExtenderActivateSettings.MaxWebRtcOnlyAddresses). It is the unit the uptime
// pass probes over webrtc, one address of an extender on each family it holds:
// an extender on both families is two, and every extender on a shared ip is
// one of its own, since each is probed through its own client. The address of
// excludePublicKey on excludeIpVersion is left out, the one an activation of
// that key on that family replaces, so an extender already counted activates
// that family again; its address on the other family is counted, so one that
// adds a family takes room for one more. A nil key leaves none out.
func CountActiveWebRtcOnlyNetworkExtenderAddresses(
	ctx context.Context,
	excludePublicKey []byte,
	excludeIpVersion int,
) int {
	count := 0
	server.Db(ctx, func(conn server.PgConn) {
		count = countActiveWebRtcOnlyNetworkExtenderAddressesInConn(ctx, conn, excludePublicKey, excludeIpVersion)
	})
	return count
}

// CountActiveWebRtcOnlyNetworkExtenderAddresses on the caller's connection or
// in its transaction.
func countActiveWebRtcOnlyNetworkExtenderAddressesInConn(
	ctx context.Context,
	query server.PgCanQuery,
	excludePublicKey []byte,
	excludeIpVersion int,
) int {
	count := 0
	result, err := query.Query(
		ctx,
		`
		SELECT COUNT(*)
		FROM network_extender
		INNER JOIN network_extender_address ON
			network_extender_address.extender_id = network_extender.extender_id AND
			network_extender_address.active
		WHERE
			network_extender.active AND
			network_extender_address.carriers ~ $1 AND
			network_extender_address.carriers !~ $2 AND
			(
				$3::bytea IS NULL OR
				network_extender.public_key != $3::bytea OR
				network_extender_address.ip_version != $4::int
			)
		`,
		extenderWebRtcCarriersPattern,
		extenderTcpCarriersPattern,
		excludePublicKey,
		excludeIpVersion,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&count))
		}
	})
	return count
}

// The lock of the operator's cap on addresses accepted on the webrtc carrier
// without tcp (ActivateNetworkExtenderWithinWebRtcOnlyRoom): one for the
// deployment, since the cap counts the addresses of every network.
const networkExtenderWebRtcOnlyCapLockKey = "network-extender-webrtc-only-cap/v1"

// The lock the activations of one identity key take turns on
// (ActivateNetworkExtenderWithinWebRtcOnlyRoom).
func networkExtenderActivationLockKey(publicKey []byte) string {
	return fmt.Sprintf("network-extender-activation/v1:%x", publicKey)
}

// The inverse, tolerant of the empty column an address with no carrier would
// have.
func splitExtenderCarriers(carriers string) []string {
	kept := []string{}
	for _, carrier := range strings.Split(carriers, ",") {
		if carrier = strings.TrimSpace(carrier); carrier != "" {
			kept = append(kept, carrier)
		}
	}
	return kept
}

// The wire form of a dns port list, which the column holds as one
// comma-separated value. Unlike the carriers, the order is not the caller's:
// the ports are stored ascending, because that is the order a client dials
// them in (L2) and the record lists them in.
func joinExtenderDnsPorts(dnsPorts []int) string {
	kept := []int{}
	for _, dnsPort := range dnsPorts {
		if dnsPort < 1 || 65535 < dnsPort || slices.Contains(kept, dnsPort) {
			continue
		}
		kept = append(kept, dnsPort)
	}
	slices.Sort(kept)
	ports := []string{}
	for _, dnsPort := range kept {
		ports = append(ports, strconv.Itoa(dnsPort))
	}
	return strings.Join(ports, ",")
}

// The inverse, tolerant of the empty column an address activated without the
// dns carrier -- or before the column existed -- has. A value that is not a
// port is dropped rather than raised: the column is data the operator wrote,
// and a record is better short one port than not signed at all.
func splitExtenderDnsPorts(dnsPorts string) []int {
	kept := []int{}
	for _, dnsPortString := range strings.Split(dnsPorts, ",") {
		dnsPort, err := strconv.Atoi(strings.TrimSpace(dnsPortString))
		if err != nil || dnsPort < 1 || 65535 < dnsPort || slices.Contains(kept, dnsPort) {
			continue
		}
		kept = append(kept, dnsPort)
	}
	slices.Sort(kept)
	return kept
}

// Reads the active addresses of one extender inside an open transaction,
// ordered by family so a signed record has a stable address order.
//
// The rows are locked, and that is load bearing rather than defensive. Two
// probe workers of one tick can deactivate the two families of one extender at
// the same instant; each transaction takes its snapshot before the other
// commits, so an unlocked read would show each of them the OTHER family still
// active and neither would revoke -- leaving an extender with no address
// marked active and no revocation ever published. Locking makes the second
// transaction fail to serialize and run again on a snapshot that includes the
// first, which is the only reading that can decide this correctly. A writer
// that may lock several addresses of an extender locks the extender's row
// first (lockNetworkExtenderInTx), so two of them queue there instead of each
// holding one address and waiting for the other's.
func getActiveNetworkExtenderAddressesInTx(
	ctx context.Context,
	tx server.PgTx,
	extenderId server.Id,
) []*NetworkExtenderAddress {
	addresses := []*NetworkExtenderAddress{}
	result, err := tx.Query(
		ctx,
		`
		SELECT
			ip_version,
			ip,
			carriers,
			dns_ports,
			activate_time,
			last_probe_time,
			last_probe_success_time,
			consecutive_probe_failures,
			last_publish_time,
			COALESCE(tcp_port, 0),
			COALESCE(udp_port, 0)
		FROM network_extender_address
		WHERE extender_id = $1 AND active
		ORDER BY ip_version
		FOR UPDATE
		`,
		extenderId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			address := &NetworkExtenderAddress{
				ExtenderId: extenderId,
				Active:     true,
			}
			var carriers string
			var dnsPorts string
			server.Raise(result.Scan(
				&address.IpVersion,
				&address.Ip,
				&carriers,
				&dnsPorts,
				&address.ActivateTime,
				&address.LastProbeTime,
				&address.LastProbeSuccessTime,
				&address.ConsecutiveProbeFailures,
				&address.LastPublishTime,
				&address.TcpPort,
				&address.UdpPort,
			))
			address.Carriers = splitExtenderCarriers(carriers)
			address.DnsPorts = splitExtenderDnsPorts(dnsPorts)
			addresses = append(addresses, address)
		}
	})
	return addresses
}

// Locks one extender's row inside an open transaction, ahead of any of its
// addresses. Every writer that locks more than one row of an extender takes
// them in this order: the extender rows in extender id order, then their
// addresses in family order. An activation upserts the extender before its
// address, a probe for an address's return and a publish read the extender
// FOR UPDATE before the addresses, and a probe's failure
// (RecordNetworkExtenderProbeResult) and an activation's retirement of the
// identities it displaced (RetireDisplacedNetworkExtenders) lock here first.
// An extender that is gone locks nothing.
func lockNetworkExtenderInTx(
	ctx context.Context,
	tx server.PgTx,
	extenderId server.Id,
) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`SELECT 1 FROM network_extender WHERE extender_id = $1 FOR UPDATE`,
		extenderId,
	))
}

// Reads one extender inside an open transaction, or nil when it is gone.
func getNetworkExtenderInTx(
	ctx context.Context,
	tx server.PgTx,
	extenderId server.Id,
) *NetworkExtender {
	var extender *NetworkExtender
	result, err := tx.Query(
		ctx,
		`
		SELECT
			network_id,
			client_id,
			public_key,
			create_time,
			tcp_port,
			udp_port,
			dns_port,
			dns_tld,
			country_code,
			active,
			revoke_time,
			record_issue_time,
			directory_tier,
			COALESCE(canary_channel, ''),
			CASE WHEN reality_public_key_network_id = network_id THEN reality_public_key END
		FROM network_extender
		WHERE extender_id = $1
		FOR UPDATE
		`,
		extenderId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			e := &NetworkExtender{ExtenderId: extenderId}
			server.Raise(result.Scan(
				&e.NetworkId,
				&e.ClientId,
				&e.PublicKey,
				&e.CreateTime,
				&e.TcpPort,
				&e.UdpPort,
				&e.DnsPort,
				&e.DnsTld,
				&e.CountryCode,
				&e.Active,
				&e.RevokeTime,
				&e.RecordIssueTime,
				&e.DirectoryTier,
				&e.CanaryChannel,
				&e.RealityPublicKey,
			))
			extender = e
		}
	})
	return extender
}

// Inserts one publish row inside an open transaction.
func insertNetworkExtenderPublishInTx(
	ctx context.Context,
	tx server.PgTx,
	extenderId server.Id,
	kind int,
	message []byte,
	createTime time.Time,
) server.Id {
	publishId := server.NewId()
	server.RaisePgResult(tx.Exec(
		ctx,
		`
		INSERT INTO network_extender_publish (
			publish_id,
			extender_id,
			kind,
			message,
			create_time
		)
		VALUES ($1, $2, $3, $4, $5)
		`,
		publishId,
		extenderId,
		kind,
		message,
		createTime.UTC(),
	))
	return publishId
}

// ActivateNetworkExtender stores one activation and publishes the record that
// describes it (C2).
//
// The extender row is keyed by its identity key, so re-activating the same key
// from another family adds the second address to the same extender rather than
// creating a second one, and the record signed here therefore lists both. A
// re-activation also clears revoke_time and raises record_issue_time, which is
// what makes the new record win over any revocation the directory already has
// (B5).
//
// A key belongs to the network that first activated it. A re-activation by
// another client of that network carries the new client; an activation by any
// other network stores nothing, signs nothing and returns nil
// (GetNetworkExtenderKeyNetworkId tells the caller why). The activation probes
// prove that the caller's address answers for the key, not that the caller
// holds it: an open extender signs any challenge and forwards any request to
// the api (A4, A5), so a post relayed through a listed extender passes them,
// and would otherwise move the extender, and the contract parties its row
// names (J2), to the poster's network.
//
// Everything is one transaction: the upserts, the signature over what they
// wrote, and the publish row. A caller that signed outside it could publish an
// address set that was never stored. The transaction reads committed rows,
// which the cap's count needs (ActivateNetworkExtenderWithinWebRtcOnlyRoom): a
// repeatable read count keeps the snapshot of before its wait for the cap's
// lock. The activations of one key take turns on the key's lock, which the
// transaction takes first, so the later reads what the first stored before it
// decides anything (the volunteer tier, volunteerGatedTierInTx). The upserts
// lock the rows they write before the store reads them, and an extender's
// other writers lock its row first (lockNetworkExtenderInTx) or write one
// address row, which the address upsert waits for, so the store reads what
// the writer it waited for committed, as the rerun after a repeatable read
// serialization failure read it.
//
// A re-activation of an address that is still active on the same ip keeps its
// consecutive probe failures (C3). Passing the activation probe is not passing
// the uptime probe, and an extender that re-activated more often than its
// failure budget lasts was otherwise never deactivated, however long its
// uptime probes failed. An address the probes deactivated, or one now on
// another ip, starts again at zero: it is new to the probes, and a budget
// spent before a revocation would deactivate it again on its first failure.
func ActivateNetworkExtender(
	ctx context.Context,
	activation *NetworkExtenderActivation,
	signRecord NetworkExtenderRecordSigner,
) *NetworkExtenderWithAddresses {
	activated, _ := ActivateNetworkExtenderWithinWebRtcOnlyRoom(ctx, activation, nil, signRecord)
	return activated
}

// ActivateNetworkExtender within the operator's room for addresses accepted on
// the webrtc carrier without tcp (connect/EXTENDER.md S8). When the address
// the activation stores is one (ExtenderAddressWebRtcOnly), the store first
// takes the cap's lock, before any row, counts those addresses with the one
// this activation replaces left out (CountActiveWebRtcOnlyNetworkExtenderAddresses),
// and asks webRtcOnlyRoom about the count: its error stores nothing and is
// returned. A nil webRtcOnlyRoom asks nothing.
//
// The caller asks the cap before its webrtc test, so a full cap refuses
// without a probe, and asks again here, where the address is stored: two
// activations of different keys that both found the cap's last place before
// either stored used to both store, one past the cap. The stores of such
// addresses take the cap's lock one at a time, each counting what the one
// before it stored. Each lock's wait is bounded by the main pool's lock bound
// (server.PgLockTimeout, 2 s); a wait past it raises out of the store with
// nothing written. The locks are taken in one order: the key's, then the
// cap's, then the extender's own rows in their order (lockNetworkExtenderInTx).
// A waiter for the key's lock holds nothing, a waiter for the cap's holds only
// its own key's, which no holder of the cap's waits for, and no other writer
// takes either, so the locks add no cycle.
func ActivateNetworkExtenderWithinWebRtcOnlyRoom(
	ctx context.Context,
	activation *NetworkExtenderActivation,
	webRtcOnlyRoom func(count int) error,
	signRecord NetworkExtenderRecordSigner,
) (activated *NetworkExtenderWithAddresses, roomErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		activated = nil
		roomErr = nil
		issueTime := server.NowUtc()

		// the activations of one key take turns, under the first lock this
		// transaction takes, so each decides the tier below over the row the
		// one before it stored: a repeatable read upsert of two activations
		// that decided apart failed to serialize and ran again, which a read
		// committed one does not
		lockAccountActionBudgetsInTx(ctx, tx, []string{networkExtenderActivationLockKey(activation.PublicKey)})

		if webRtcOnlyRoom != nil && ExtenderAddressWebRtcOnly(activation.Carriers) {
			lockAccountActionBudgetsInTx(ctx, tx, []string{networkExtenderWebRtcOnlyCapLockKey})
			roomErr = webRtcOnlyRoom(countActiveWebRtcOnlyNetworkExtenderAddressesInConn(
				ctx,
				tx,
				activation.PublicKey,
				activation.IpVersion,
			))
			if roomErr != nil {
				return
			}
		}

		// the tier the upsert writes: the policy's, or the gated tier where
		// the volunteer share selects a key the store may gate. The decision
		// and the upsert are one transaction under the key's lock, so two
		// activations of one key never decide apart: the later decides over
		// the row the first stored
		requestedTier := activation.DirectoryTier
		if requestedTier == connect.ExtenderDirectoryTierOpen &&
			activation.VolunteerGated &&
			volunteerGatedTierInTx(ctx, tx, activation) {
			requestedTier = connect.ExtenderDirectoryTierGated
		}

		// false when the key is another network's: the upsert neither
		// inserts nor updates, and returns no row
		stored := false
		var extenderId server.Id
		var createTime time.Time
		// the canary designation is the operator's and outlives a
		// re-activation; the tier follows the activating network's policy
		var canaryChannel string
		// except that an extender that ever held a measurement certificate
		// stays where it is rather than moving into the gated tier, unless an
		// operator accepted that exposure (lag.dev/PLAN.md A9); the tier the
		// row keeps is the one the record is signed into
		var directoryTier int
		// the camouflage key this activation stored, as a record reads it
		// (phase 14b): the posting network is the activating one, which the
		// upsert only ever updates the row of
		var realityPublicKey []byte
		result, err := tx.Query(
			ctx,
			`
			INSERT INTO network_extender (
				extender_id,
				network_id,
				client_id,
				public_key,
				create_time,
				tcp_port,
				udp_port,
				dns_port,
				dns_tld,
				country_code,
				active,
				revoke_time,
				record_issue_time,
				location_id,
				city_location_id,
				region_location_id,
				country_location_id,
				directory_tier,
				reality_public_key,
				reality_public_key_network_id,
				accuracy_km
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, true, NULL, $11, $12, $13, $14, $15, $16, $17, $2, $18)
			ON CONFLICT (public_key) DO UPDATE
			SET
				client_id = $3,
				tcp_port = $6,
				udp_port = $7,
				dns_port = $8,
				dns_tld = $9,
				country_code = $10,
				active = true,
				revoke_time = NULL,
				record_issue_time = $11,
				location_id = $12,
				city_location_id = $13,
				region_location_id = $14,
				country_location_id = $15,
				directory_tier = CASE
					WHEN
						network_extender.measurement_ever_issued AND
						NOT network_extender.measurement_exposure_accepted AND
						$16 != 0
					THEN network_extender.directory_tier
					ELSE $16
				END,
				reality_public_key = $17,
				reality_public_key_network_id = $2,
				accuracy_km = $18
			WHERE network_extender.network_id = $2
			RETURNING
				extender_id,
				create_time,
				COALESCE(canary_channel, ''),
				directory_tier,
				CASE WHEN network_extender.reality_public_key_network_id = network_extender.network_id THEN network_extender.reality_public_key END
			`,
			server.NewId(),
			activation.NetworkId,
			activation.ClientId,
			activation.PublicKey,
			issueTime,
			activation.TcpPort,
			activation.UdpPort,
			activation.DnsPort,
			activation.DnsTld,
			activation.CountryCode,
			issueTime,
			activation.LocationId,
			activation.CityLocationId,
			activation.RegionLocationId,
			activation.CountryLocationId,
			requestedTier,
			activation.RealityPublicKey,
			activation.AccuracyKm,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&extenderId, &createTime, &canaryChannel, &directoryTier, &realityPublicKey))
				stored = true
			}
		})
		if !stored {
			// the key is another network's: no address, no history row, no
			// record and no publish
			return
		}

		// the address keeps the ports it was probed on, which a router's
		// mapping may make its family's alone (connect/EXTENDER.md S10)
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO network_extender_address (
				extender_id,
				ip_version,
				ip,
				carriers,
				dns_ports,
				activate_time,
				consecutive_probe_failures,
				active,
				tcp_port,
				udp_port
			)
			VALUES ($1, $2, $3, $4, $5, $6, 0, true, NULLIF($7::int, 0), NULLIF($8::int, 0))
			ON CONFLICT (extender_id, ip_version) DO UPDATE
			SET
				ip = $3,
				carriers = $4,
				dns_ports = $5,
				activate_time = $6,
				consecutive_probe_failures = CASE
					WHEN
						network_extender_address.active AND
						network_extender_address.ip = EXCLUDED.ip
					THEN network_extender_address.consecutive_probe_failures
					ELSE 0
				END,
				active = true,
				tcp_port = EXCLUDED.tcp_port,
				udp_port = EXCLUDED.udp_port
			`,
			extenderId,
			activation.IpVersion,
			activation.Ip,
			joinExtenderCarriers(activation.Carriers),
			joinExtenderDnsPorts(activation.DnsPorts),
			issueTime,
			activation.TcpPort,
			activation.UdpPort,
		))

		// the history row: the country this activation came from, as of now
		// (M1); the place and its radius are the directory row's
		insertNetworkExtenderActivationInTx(ctx, tx, extenderId, activation, issueTime)

		extender := &NetworkExtender{
			ExtenderId:      extenderId,
			NetworkId:       activation.NetworkId,
			ClientId:        activation.ClientId,
			PublicKey:       activation.PublicKey,
			CreateTime:      createTime,
			TcpPort:         activation.TcpPort,
			UdpPort:         activation.UdpPort,
			DnsPort:         activation.DnsPort,
			DnsTld:          activation.DnsTld,
			CountryCode:     activation.CountryCode,
			Active:          true,
			RecordIssueTime: &issueTime,
			// the four ids this activation just wrote; the last activation of
			// either family wins, so an extender's location is always the one
			// its most recent address resolved to (M1)
			LocationId:        activation.LocationId,
			CityLocationId:    activation.CityLocationId,
			RegionLocationId:  activation.RegionLocationId,
			CountryLocationId: activation.CountryLocationId,
			// the record signed now carries the derived country while the
			// extender has one (connect/GEOMAP.md §6); a re-activation writes a
			// new genesis, which the next derivation solves from
			DerivedCountryCode:      derivedCountryCodeInTx(ctx, tx, extenderId),
			DirectoryTier:           directoryTier,
			CanaryChannel:           canaryChannel,
			MeasurementCertNotAfter: networkExtenderMeasurementCertNotAfterInTx(ctx, tx, extenderId),
			RealityPublicKey:        realityPublicKey,
		}
		addresses := getActiveNetworkExtenderAddressesInTx(ctx, tx, extenderId)

		message, err := signRecord(extender, addresses, issueTime)
		server.Raise(err)
		// a gated extender and a canary are carried by no open channel (R1,
		// R4): the record answers the caller and goes on no publish queue
		if extender.OpenChannelPublishable() {
			insertNetworkExtenderPublishInTx(
				ctx,
				tx,
				extenderId,
				NetworkExtenderPublishKindRecord,
				message,
				issueTime,
			)
		}

		activated = &NetworkExtenderWithAddresses{
			Extender:  extender,
			Addresses: addresses,
		}
	}, server.TxReadCommitted)

	return
}

// GetNetworkExtenderKeyNetworkId returns the network an identity key is
// registered to, and false for a key that no network has activated. An
// activation reads it before it probes, so a key another network holds is
// refused without dialing the caller or spending a budget, and
// ActivateNetworkExtender refuses it again, atomically, when it stores.
func GetNetworkExtenderKeyNetworkId(
	ctx context.Context,
	publicKey []byte,
) (networkId server.Id, registered bool) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT network_id
			FROM network_extender
			WHERE public_key = $1
			`,
			publicKey,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&networkId))
				registered = true
			}
		})
	})
	return
}

// Testing_NetworkExtenderProbeBarrier, when set, runs inside the probe result
// transaction after the address has been deactivated and before the remaining
// addresses are read.
//
// It exists so a test can force the one interleaving that decides whether an
// extender is revoked: another worker deactivating the sibling family and
// committing while this transaction is already open. Test only, and never set
// in production.
var Testing_NetworkExtenderProbeBarrier func()

// What one probe result changed, so the task can log it and a test can assert
// it without re-reading the rows.
type NetworkExtenderProbeOutcome struct {
	AddressDeactivated bool
	ExtenderRevoked    bool
}

// RecordNetworkExtenderProbeResult applies one uptime probe result (C3).
//
// A success resets the failure counter, which is what makes the budget
// consecutive rather than cumulative: an extender that flaps is not eventually
// removed for the sum of its bad minutes. A failure spends one attempt, and
// the address is deactivated on the attempt that reaches
// maxConsecutiveProbeFailures, and keeps that count. A new activation
// re-enables it, and so does a passing probe for its return while it last
// worked recently (RecordNetworkExtenderRecoveryProbeResult); past that window
// a dead address costs the probe task nothing.
//
// Losing the last active address revokes the extender: the revocation is
// signed and queued in the same transaction that deactivates the address, so
// the directory can never learn of an extender that was removed here without
// also learning why.
//
// A result for an address that is already inactive, or for an extender that is
// gone, changes nothing.
func RecordNetworkExtenderProbeResult(
	ctx context.Context,
	extenderId server.Id,
	ipVersion int,
	success bool,
	probeTime time.Time,
	maxConsecutiveProbeFailures int,
	signRevocation NetworkExtenderRevocationSigner,
) *NetworkExtenderProbeOutcome {
	outcome := &NetworkExtenderProbeOutcome{}

	server.Tx(ctx, func(tx server.PgTx) {
		*outcome = NetworkExtenderProbeOutcome{}

		if success {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				UPDATE network_extender_address
				SET
					consecutive_probe_failures = 0,
					last_probe_time = $3,
					last_probe_success_time = $3
				WHERE extender_id = $1 AND ip_version = $2 AND active
				`,
				extenderId,
				ipVersion,
				probeTime.UTC(),
			))
			return
		}

		// The extender's row first, then its addresses: the order an
		// activation, a probe for an address's return and a publish take them
		// in (lockNetworkExtenderInTx). A failure may deactivate its address
		// and then lock the extender's other addresses to decide the
		// revocation, so two workers of one pass that failed the two families
		// of one extender, each holding its own address first, each waited for
		// the other's: PostgreSQL broke the cycle after deadlock_timeout and
		// Tx ran the loser again (Main 2026-12-09, 9-16 an hour). Now the
		// second waits for the extender's row. A success writes one row and
		// waits for nothing while it holds it, so it takes no lock first.
		lockNetworkExtenderInTx(ctx, tx, extenderId)

		var consecutiveProbeFailures int
		found := false
		result, err := tx.Query(
			ctx,
			`
			UPDATE network_extender_address
			SET
				consecutive_probe_failures = consecutive_probe_failures + 1,
				last_probe_time = $3
			WHERE extender_id = $1 AND ip_version = $2 AND active
			RETURNING consecutive_probe_failures
			`,
			extenderId,
			ipVersion,
			probeTime.UTC(),
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&consecutiveProbeFailures))
				found = true
			}
		})
		if !found || consecutiveProbeFailures < maxConsecutiveProbeFailures {
			return
		}

		server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE network_extender_address
			SET active = false
			WHERE extender_id = $1 AND ip_version = $2
			`,
			extenderId,
			ipVersion,
		))
		outcome.AddressDeactivated = true

		if Testing_NetworkExtenderProbeBarrier != nil {
			Testing_NetworkExtenderProbeBarrier()
		}
		if 0 < len(getActiveNetworkExtenderAddressesInTx(ctx, tx, extenderId)) {
			return
		}
		extender := getNetworkExtenderInTx(ctx, tx, extenderId)
		if extender == nil || !extender.Active {
			return
		}

		revokeNetworkExtenderInTx(ctx, tx, extender, probeTime, signRevocation)
		outcome.ExtenderRevoked = true
	})

	return outcome
}

// Revokes an active extender that has just lost its last active address,
// inside the transaction that deactivated it: the extender is inactive from
// revokeTime, and the revocation signed at the same time is queued with it, so
// the directory never learns of a withdrawal without its proof, and the seed's
// revocation, which is signed at the stored time, orders exactly as the queued
// one. The probes revoke through here (RecordNetworkExtenderProbeResult), and
// so does an activation that displaces an identity
// (RetireDisplacedNetworkExtenders).
func revokeNetworkExtenderInTx(
	ctx context.Context,
	tx server.PgTx,
	extender *NetworkExtender,
	revokeTime time.Time,
	signRevocation NetworkExtenderRevocationSigner,
) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
		UPDATE network_extender
		SET active = false, revoke_time = $2
		WHERE extender_id = $1
		`,
		extender.ExtenderId,
		revokeTime.UTC(),
	))
	message, err := signRevocation(extender, revokeTime)
	server.Raise(err)
	insertNetworkExtenderPublishInTx(
		ctx,
		tx,
		extender.ExtenderId,
		NetworkExtenderPublishKindRevocation,
		message,
		revokeTime,
	)
}

// PublishNetworkExtenderRecord signs and queues a fresh record for one
// extender and stamps its active addresses (C4).
//
// The stamp is what moves the extender to the back of the drip order, so it
// belongs in the same transaction as the record it accounts for: a stamp
// without a record would skip the extender for a whole rotation, and a record
// without a stamp would republish it every tick.
//
// Returns false when the extender went inactive or lost its last address
// between being selected and being published, which is expected under a
// concurrent probe tick and is not an error.
func PublishNetworkExtenderRecord(
	ctx context.Context,
	extenderId server.Id,
	signRecord NetworkExtenderRecordSigner,
) bool {
	published := false

	server.Tx(ctx, func(tx server.PgTx) {
		published = false

		extender := getNetworkExtenderInTx(ctx, tx, extenderId)
		if extender == nil || !extender.Active {
			return
		}
		if !extender.OpenChannelPublishable() {
			// never on the queue (R1, R4): the selection leaves these out,
			// and this is the backstop for an extender whose tier moved
			// between the selection and the publish
			return
		}
		addresses := getActiveNetworkExtenderAddressesInTx(ctx, tx, extenderId)
		if len(addresses) == 0 {
			return
		}
		extender.DerivedCountryCode = derivedCountryCodeInTx(ctx, tx, extenderId)
		extender.MeasurementCertNotAfter = networkExtenderMeasurementCertNotAfterInTx(ctx, tx, extenderId)

		issueTime := server.NowUtc()
		message, err := signRecord(extender, addresses, issueTime)
		server.Raise(err)
		insertNetworkExtenderPublishInTx(
			ctx,
			tx,
			extenderId,
			NetworkExtenderPublishKindRecord,
			message,
			issueTime,
		)

		// record_issue_time tracks the newest record of this extender, which
		// a republish is as much as an activation is
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE network_extender
			SET record_issue_time = $2
			WHERE extender_id = $1
			`,
			extenderId,
			issueTime,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE network_extender_address
			SET last_publish_time = $2
			WHERE extender_id = $1 AND active
			`,
			extenderId,
			issueTime,
		))
		published = true
	})

	return published
}

// GetActiveNetworkExtenderProbeTargets reads every address the uptime task
// probes (C3), oldest probe first so a run that is cut short still makes
// progress through the set rather than re-probing the same head.
func GetActiveNetworkExtenderProbeTargets(ctx context.Context) []*NetworkExtenderProbeTarget {
	targets := []*NetworkExtenderProbeTarget{}

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				network_extender.extender_id,
				network_extender.network_id,
				network_extender.client_id,
				network_extender.public_key,
				network_extender.tcp_port,
				network_extender.dns_tld,
				network_extender_address.ip_version,
				network_extender_address.ip,
				network_extender_address.carriers,
				CASE WHEN network_extender.reality_public_key_network_id = network_extender.network_id THEN network_extender.reality_public_key END,
				COALESCE(network_extender_address.tcp_port, 0)
			FROM network_extender
			INNER JOIN network_extender_address ON
				network_extender_address.extender_id = network_extender.extender_id AND
				network_extender_address.active
			WHERE network_extender.active
			ORDER BY network_extender_address.last_probe_time ASC NULLS FIRST
			`,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				target := &NetworkExtenderProbeTarget{}
				var carriers string
				var addressTcpPort int
				server.Raise(result.Scan(
					&target.ExtenderId,
					&target.NetworkId,
					&target.ClientId,
					&target.PublicKey,
					&target.TcpPort,
					&target.DnsTld,
					&target.IpVersion,
					&target.Ip,
					&carriers,
					&target.RealityPublicKey,
					&addressTcpPort,
				))
				target.Carriers = splitExtenderCarriers(carriers)
				// the address's own port, which a router's mapping may make its
				// family's alone (connect/EXTENDER.md S10); an address activated
				// before it was kept is on the extender's
				if 0 < addressTcpPort {
					target.TcpPort = addressTcpPort
				}
				targets = append(targets, target)
			}
		})
	})

	return targets
}

// GetActiveNetworkExtenderDnsAddresses reads every address the geo dns sets
// may hold (C5): one row per active address of an active extender, with the
// country its record carries -- its derived location's while it has one, else
// the one it activated from (RecordCountryCode) -- so a continent set holds
// exactly the extenders whose records name that continent.
//
// The order is stable rather than random. The sampler does its own shuffling
// from a seeded source, so a random order here would only make one tick's
// sets impossible to reproduce for the same reason the sampler is seeded.
//
// An address accepted on the webrtc carrier alone is left out
// (ExtenderAddressFirstContact): the dns sets and the seed cohort drawn from
// this pool are a client's first contact, and the webrtc carrier signals
// through an exchange connection a client in first contact does not have
// (connect/EXTENDER.md S8).
//
// stableBefore is ExtenderSampleSettings.StableBefore at the time of the
// draw. An address is Unstable when its extender's identity was created after
// it, when a revocation of the identity was queued after it, or when the
// address failed its latest uptime probe. Every revocation is queued as a
// publish row (revokeNetworkExtenderInTx), so an identity withdrawn and back
// within the window is caught; one revoked before the window and back within
// it is judged by its age alone. The revocations are read through the
// queue's publish time index, which bounds the read to the window's rows.
func GetActiveNetworkExtenderDnsAddresses(ctx context.Context, stableBefore time.Time) []*NetworkExtenderDnsAddress {
	addresses := []*NetworkExtenderDnsAddress{}

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				network_extender.extender_id,
				network_extender.network_id,
				network_extender.public_key,
				COALESCE(LOWER(derived_country.country_code::text), network_extender.country_code::text),
				network_extender_address.ip_version,
				network_extender_address.ip,
				network_extender.directory_tier,
				COALESCE(network_extender.canary_channel, ''),
				network_extender_address.carriers,
				network_extender.create_time,
				(
					$2 < network_extender.create_time OR
					revocation.extender_id IS NOT NULL OR
					0 < network_extender_address.consecutive_probe_failures
				)
			FROM network_extender
			INNER JOIN network_extender_address ON
				network_extender_address.extender_id = network_extender.extender_id AND
				network_extender_address.active
			LEFT JOIN derived_location ON
				derived_location.node_kind = $1 AND
				derived_location.node_id = network_extender.extender_id
			LEFT JOIN location AS derived_country ON
				derived_country.location_id = derived_location.country_location_id
			LEFT JOIN (
				SELECT DISTINCT extender_id
				FROM network_extender_publish
				WHERE
					(published_time IS NULL OR $2 < published_time) AND
					$2 < create_time AND
					kind = $3
			) AS revocation ON
				revocation.extender_id = network_extender.extender_id
			WHERE network_extender.active
			ORDER BY network_extender.extender_id, network_extender_address.ip_version
			`,
			DerivedLocationNodeKindExtender,
			stableBefore.UTC(),
			NetworkExtenderPublishKindRevocation,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				address := &NetworkExtenderDnsAddress{}
				var carriers string
				server.Raise(result.Scan(
					&address.ExtenderId,
					&address.NetworkId,
					&address.PublicKey,
					&address.CountryCode,
					&address.IpVersion,
					&address.Ip,
					&address.DirectoryTier,
					&address.CanaryChannel,
					&carriers,
					&address.CreateTime,
					&address.Unstable,
				))
				if !ExtenderAddressFirstContact(splitExtenderCarriers(carriers)) {
					continue
				}
				addresses = append(addresses, address)
			}
		})
	})

	return addresses
}

// CountActiveNetworkExtenders counts the open tier's extenders with at least
// one active address, canaries left out, which is the population the drip has
// to rotate through (C4, R1): a gated extender is never dripped and a canary
// is published in its one place alone.
func CountActiveNetworkExtenders(ctx context.Context) int {
	count := 0

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT COUNT(DISTINCT network_extender.extender_id)
			FROM network_extender
			INNER JOIN network_extender_address ON
				network_extender_address.extender_id = network_extender.extender_id AND
				network_extender_address.active
			WHERE
				network_extender.active AND
				network_extender.directory_tier = $1 AND
				network_extender.canary_channel IS NULL
			`,
			connect.ExtenderDirectoryTierOpen,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&count))
			}
		})
	})

	return count
}

// Selects what the next drip tick republishes (C4; connect/GEOMAP.md §2.8):
// the oldest-first batch of up to `limit` active extenders, plus every active
// extender whose latest publish is before `staleBefore`, however many that
// is, each once.
//
// The batch order key is the oldest publish stamp over the extender's active
// addresses, with never-published sorting first. A null cannot be folded in by
// MIN, which ignores nulls and would rank an extender with one fresh address
// and one never-published address by the fresh one, so the null is mapped to
// the earliest representable time instead.
//
// The latest publish is record_issue_time, the newest record signed for the
// extender by an activation or by the drip: that is the record every client
// holds, so once it is older than `staleBefore` the extender is released on
// this tick whatever the batch. A batch sized to rotate the set on time can
// still fall behind -- a tick that ran late, a taskworker that was down, a
// population that grew between ticks -- and without this an extender that
// stays up would reach the expired tier of every client at once. An extender
// never signed for has no latest publish and is always stale. The result is
// in batch order, so a tick cut short has published the oldest first.
func GetNetworkExtenderIdsForPublish(ctx context.Context, limit int, staleBefore time.Time) []server.Id {
	extenderIds := []server.Id{}

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			WITH active_extender AS (
				SELECT
					network_extender.extender_id,
					MIN(COALESCE(
						network_extender_address.last_publish_time,
						TIMESTAMP '-infinity'
					)) AS publish_order,
					COALESCE(
						network_extender.record_issue_time,
						TIMESTAMP '-infinity'
					) AS latest_publish_time
				FROM network_extender
				INNER JOIN network_extender_address ON
					network_extender_address.extender_id = network_extender.extender_id AND
					network_extender_address.active
				WHERE
					network_extender.active AND
					network_extender.directory_tier = $3 AND
					network_extender.canary_channel IS NULL
				GROUP BY network_extender.extender_id, network_extender.record_issue_time
			),
			batch AS (
				SELECT extender_id
				FROM active_extender
				ORDER BY publish_order ASC, extender_id ASC
				LIMIT $1
			)
			SELECT active_extender.extender_id
			FROM active_extender
			WHERE
				active_extender.latest_publish_time < $2 OR
				active_extender.extender_id IN (SELECT extender_id FROM batch)
			ORDER BY active_extender.publish_order ASC, active_extender.extender_id ASC
			`,
			limit,
			staleBefore.UTC(),
			connect.ExtenderDirectoryTierOpen,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var extenderId server.Id
				server.Raise(result.Scan(&extenderId))
				extenderIds = append(extenderIds, extenderId)
			}
		})
	})

	return extenderIds
}

// GetRandomActiveNetworkExtenders samples active extenders with their active
// addresses, which is what an activation answers with as bootstrap (C2).
//
// excludeExtenderId leaves one extender out, normally the one being activated,
// which has no use for its own record in the sample. The zero id excludes
// nothing.
//
// Only an extender with an active address that can be a first contact is
// sampled (ExtenderAddressFirstContact): a bootstrap is what a client starts
// from, and an extender accepted on the webrtc carrier alone is reached only
// through an exchange connection (connect/EXTENDER.md S8). Its record keeps
// every active address of the extender.
//
// Every network may fill the whole sample. An activation's bootstrap holds each
// network to its quota (GetRandomActiveNetworkExtendersUnderNetworkQuota).
func GetRandomActiveNetworkExtenders(
	ctx context.Context,
	limit int,
	excludeExtenderId server.Id,
) []*NetworkExtenderWithAddresses {
	return GetRandomActiveNetworkExtendersUnderNetworkQuota(ctx, limit, limit, excludeExtenderId)
}

// GetRandomActiveNetworkExtendersUnderNetworkQuota is GetRandomActiveNetworkExtenders
// with each network held to networkQuota of the sample while others can fill
// it (ExtenderSampleSettings): the candidates are drawn in a random order, and
// the sample takes, in that order, each one among the first networkQuota of
// its network's, then, when that leaves it short, the rest in the same order.
// A quota of limit or more is no cap.
func GetRandomActiveNetworkExtendersUnderNetworkQuota(
	ctx context.Context,
	limit int,
	networkQuota int,
	excludeExtenderId server.Id,
) []*NetworkExtenderWithAddresses {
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
				derived_location.node_kind = $3 AND
				derived_location.node_id = network_extender.extender_id
			LEFT JOIN location AS derived_country ON
				derived_country.location_id = derived_location.country_location_id
			WHERE network_extender.extender_id IN (
				SELECT drawn.extender_id
				FROM (
					SELECT
						candidate.extender_id,
						candidate.draw,
						ROW_NUMBER() OVER (
							PARTITION BY candidate.network_id
							ORDER BY candidate.draw
						) AS network_rank
					FROM (
						SELECT
							sampled.extender_id,
							sampled.network_id,
							random() AS draw
						FROM network_extender sampled
						INNER JOIN network_extender_address sampled_address ON
							sampled_address.extender_id = sampled.extender_id AND
							sampled_address.active
						WHERE
							sampled.active AND
							sampled.extender_id != $2 AND
							sampled.directory_tier = $4 AND
							sampled.canary_channel IS NULL AND
							sampled_address.carriers ~ $5
						GROUP BY sampled.extender_id, sampled.network_id
					) AS candidate
				) AS drawn
				-- the first of each network's, up to its quota, in the draw's
				-- order, and then the rest in the same order
				ORDER BY drawn.network_rank > $6, drawn.draw
				LIMIT $1
			)
			ORDER BY network_extender.extender_id, network_extender_address.ip_version
			`,
			limit,
			excludeExtenderId,
			DerivedLocationNodeKindExtender,
			connect.ExtenderDirectoryTierOpen,
			extenderFirstContactCarriersPattern,
			networkQuota,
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

		// what each bootstrap record says about the measurement api
		// (lag.dev/PLAN.md C10), on the same connection
		measurementCertNotAfters := getNetworkExtenderMeasurementCertNotAftersInConn(ctx, conn, extenderIds)
		for _, extenderId := range extenderIds {
			entry := extenderWithAddresses[extenderId]
			if notAfter, ok := measurementCertNotAfters[extenderId]; ok {
				entry.Extender.MeasurementCertNotAfter = &notAfter
			}
			extenders = append(extenders, entry)
		}
	})

	return extenders
}

// ClaimUnpublishedExtenderPublishes takes the head of the outbound queue for
// the gossip service (C6, phase 5b).
//
// SKIP LOCKED is what lets a second replica run at all: it takes the next
// rows rather than blocking on the first replica's, so two services drain the
// queue together instead of one waiting behind the other. The lock lasts only
// as long as this transaction, so what a claim returns is a list of candidates:
// another replica may have claimed them too, and PublishExtenderPublish decides
// which of them publishes a row.
func ClaimUnpublishedExtenderPublishes(ctx context.Context, limit int) []*NetworkExtenderPublish {
	publishes := []*NetworkExtenderPublish{}

	server.Tx(ctx, func(tx server.PgTx) {
		publishes = []*NetworkExtenderPublish{}

		result, err := tx.Query(
			ctx,
			`
			SELECT
				publish_id,
				extender_id,
				kind,
				message,
				create_time
			FROM network_extender_publish
			WHERE published_time IS NULL
			ORDER BY create_time ASC, publish_id ASC
			LIMIT $1
			FOR UPDATE SKIP LOCKED
			`,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				publish := &NetworkExtenderPublish{}
				server.Raise(result.Scan(
					&publish.PublishId,
					&publish.ExtenderId,
					&publish.Kind,
					&publish.Message,
					&publish.CreateTime,
				))
				publishes = append(publishes, publish)
			}
		})
	})

	return publishes
}

// PublishExtenderPublish publishes one queue row and stamps it as delivered,
// unless another replica did or is doing so. `publish` runs with the row locked:
// a second replica that claimed the same row skips it while the lock is held, and
// finds it stamped afterwards. Reports whether `publish` ran, and its error. A row
// whose publish failed is not stamped.
//
// The stamp comes after the publish, so a replica that dies between the two, or
// whose transaction does not commit, leaves the row to the next claim of any
// replica, which publishes it again. Publishing twice is harmless, since gossip
// is idempotent, while losing a record is not. The transaction is as long as the
// publish, which hands the message to the node's own queue.
func PublishExtenderPublish(
	ctx context.Context,
	publishId server.Id,
	publish func() error,
) (ran bool, publishErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		unpublished := false
		result, err := tx.Query(
			ctx,
			`
			SELECT publish_id
			FROM network_extender_publish
			WHERE publish_id = $1 AND published_time IS NULL
			FOR UPDATE SKIP LOCKED
			`,
			publishId,
		)
		server.WithPgResult(result, err, func() {
			unpublished = result.Next()
		})
		if !unpublished {
			return
		}

		// the transaction may run again when its commit failed, and what was
		// published by then only needs its stamp
		if !ran {
			publishErr = publish()
			ran = true
		}
		if publishErr != nil {
			return
		}

		server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE network_extender_publish
			SET published_time = $2
			WHERE publish_id = $1
			`,
			publishId,
			server.NowUtc(),
		))
	}, server.TxReadCommitted)
	return
}

// Testing_CreateNetworkExtender writes one extender and its addresses exactly
// as given, so a test can start from a state the normal writes would take
// several ticks to reach.
func Testing_CreateNetworkExtender(
	ctx context.Context,
	extender *NetworkExtender,
	addresses []*NetworkExtenderAddress,
) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO network_extender (
				extender_id,
				network_id,
				client_id,
				public_key,
				create_time,
				tcp_port,
				udp_port,
				dns_port,
				dns_tld,
				country_code,
				active,
				revoke_time,
				record_issue_time,
				location_id,
				city_location_id,
				region_location_id,
				country_location_id
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
			`,
			extender.ExtenderId,
			extender.NetworkId,
			extender.ClientId,
			extender.PublicKey,
			extender.CreateTime.UTC(),
			extender.TcpPort,
			extender.UdpPort,
			extender.DnsPort,
			extender.DnsTld,
			extender.CountryCode,
			extender.Active,
			extender.RevokeTime,
			extender.RecordIssueTime,
			extender.LocationId,
			extender.CityLocationId,
			extender.RegionLocationId,
			extender.CountryLocationId,
		))
		for _, address := range addresses {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				INSERT INTO network_extender_address (
					extender_id,
					ip_version,
					ip,
					carriers,
					dns_ports,
					activate_time,
					last_probe_time,
					last_probe_success_time,
					consecutive_probe_failures,
					active,
					last_publish_time,
					tcp_port,
					udp_port
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NULLIF($12::int, 0), NULLIF($13::int, 0))
				`,
				extender.ExtenderId,
				address.IpVersion,
				address.Ip,
				joinExtenderCarriers(address.Carriers),
				joinExtenderDnsPorts(address.DnsPorts),
				address.ActivateTime.UTC(),
				address.LastProbeTime,
				address.LastProbeSuccessTime,
				address.ConsecutiveProbeFailures,
				address.Active,
				address.LastPublishTime,
				address.TcpPort,
				address.UdpPort,
			))
		}
	})
}

// Testing_CreateNetworkExtenderPopulation bulk-creates count active extenders,
// each with one active v6 address the drip has never published, in one
// statement. Each carries the record issue time of the activation that
// created it, as a real activation does, so the population is fresh rather
// than stale to the drip (GetNetworkExtenderIdsForPublish).
//
// The drip's batch only grows past its floor above several hundred active
// extenders, so a test of that boundary needs a population no row-at-a-time
// helper could build in reasonable time. Keys and addresses are derived from
// the series index, so they are unique, synthetic and reproducible.
func Testing_CreateNetworkExtenderPopulation(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	count int,
) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			WITH created AS (
				INSERT INTO network_extender (
					extender_id,
					network_id,
					client_id,
					public_key,
					create_time,
					active,
					record_issue_time
				)
				SELECT
					gen_random_uuid(),
					$1,
					$2,
					sha256(('extender-population-' || i::text)::bytea),
					$3,
					true,
					$3
				FROM generate_series(1, $4) AS i
				RETURNING extender_id
			)
			INSERT INTO network_extender_address (
				extender_id,
				ip_version,
				ip,
				carriers,
				activate_time,
				active
			)
			SELECT
				created.extender_id,
				6,
				('2001:db8::'::inet + row_number() OVER (ORDER BY created.extender_id))::inet,
				'tcp',
				$3,
				true
			FROM created
			`,
			networkId,
			clientId,
			server.NowUtc(),
			count,
		))
	})
}

// Testing_GetNetworkExtender reads one extender with every address it has,
// active or not, which is what an assertion about a deactivated address needs.
func Testing_GetNetworkExtender(
	ctx context.Context,
	extenderId server.Id,
) *NetworkExtenderWithAddresses {
	var entry *NetworkExtenderWithAddresses

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				network_id,
				client_id,
				public_key,
				create_time,
				tcp_port,
				udp_port,
				dns_port,
				dns_tld,
				country_code,
				active,
				revoke_time,
				record_issue_time,
				location_id,
				city_location_id,
				region_location_id,
				country_location_id
			FROM network_extender
			WHERE extender_id = $1
			`,
			extenderId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				extender := &NetworkExtender{ExtenderId: extenderId}
				server.Raise(result.Scan(
					&extender.NetworkId,
					&extender.ClientId,
					&extender.PublicKey,
					&extender.CreateTime,
					&extender.TcpPort,
					&extender.UdpPort,
					&extender.DnsPort,
					&extender.DnsTld,
					&extender.CountryCode,
					&extender.Active,
					&extender.RevokeTime,
					&extender.RecordIssueTime,
					&extender.LocationId,
					&extender.CityLocationId,
					&extender.RegionLocationId,
					&extender.CountryLocationId,
				))
				entry = &NetworkExtenderWithAddresses{
					Extender:  extender,
					Addresses: []*NetworkExtenderAddress{},
				}
			}
		})
		if entry == nil {
			return
		}

		result, err = conn.Query(
			ctx,
			`
			SELECT
				ip_version,
				ip,
				carriers,
				dns_ports,
				activate_time,
				last_probe_time,
				last_probe_success_time,
				consecutive_probe_failures,
				active,
				last_publish_time,
				COALESCE(tcp_port, 0),
				COALESCE(udp_port, 0)
			FROM network_extender_address
			WHERE extender_id = $1
			ORDER BY ip_version
			`,
			extenderId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				address := &NetworkExtenderAddress{ExtenderId: extenderId}
				var carriers string
				var dnsPorts string
				server.Raise(result.Scan(
					&address.IpVersion,
					&address.Ip,
					&carriers,
					&dnsPorts,
					&address.ActivateTime,
					&address.LastProbeTime,
					&address.LastProbeSuccessTime,
					&address.ConsecutiveProbeFailures,
					&address.Active,
					&address.LastPublishTime,
					&address.TcpPort,
					&address.UdpPort,
				))
				address.Carriers = splitExtenderCarriers(carriers)
				address.DnsPorts = splitExtenderDnsPorts(dnsPorts)
				entry.Addresses = append(entry.Addresses, address)
			}
		})
	})

	return entry
}

// Testing_DeactivateNetworkExtenderAddress deactivates one address directly,
// which is what another probe worker that has just spent the last of its
// budget leaves behind.
func Testing_DeactivateNetworkExtenderAddress(
	ctx context.Context,
	extenderId server.Id,
	ipVersion int,
) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE network_extender_address
			SET active = false
			WHERE extender_id = $1 AND ip_version = $2
			`,
			extenderId,
			ipVersion,
		))
	})
}

// Testing_GetNetworkExtenderPublishes reads the whole outbound queue, oldest
// first, stamped rows included.
func Testing_GetNetworkExtenderPublishes(ctx context.Context) []*NetworkExtenderPublish {
	publishes := []*NetworkExtenderPublish{}

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				publish_id,
				extender_id,
				kind,
				message,
				create_time,
				published_time
			FROM network_extender_publish
			ORDER BY create_time ASC, publish_id ASC
			`,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				publish := &NetworkExtenderPublish{}
				server.Raise(result.Scan(
					&publish.PublishId,
					&publish.ExtenderId,
					&publish.Kind,
					&publish.Message,
					&publish.CreateTime,
					&publish.PublishedTime,
				))
				publishes = append(publishes, publish)
			}
		})
	})

	return publishes
}

// Testing_HoldExtenderPublishLock locks the given queue rows and runs hold
// while the lock is held, then releases it by failing the transaction.
//
// This is how a test observes SKIP LOCKED deterministically: a concurrent
// claim made from inside hold must skip exactly these rows, with no timing
// assumption about two racing claims.
func Testing_HoldExtenderPublishLock(
	ctx context.Context,
	publishIds []server.Id,
	hold func(),
) {
	held := fmt.Errorf("testing_hold_extender_publish_lock")
	func() {
		defer func() {
			if err := recover(); err != nil && err != held {
				panic(err)
			}
		}()
		server.Tx(ctx, func(tx server.PgTx) {
			for _, publishId := range publishIds {
				result, err := tx.Query(
					ctx,
					`
					SELECT publish_id
					FROM network_extender_publish
					WHERE publish_id = $1
					FOR UPDATE
					`,
					publishId,
				)
				server.WithPgResult(result, err, func() {
					for result.Next() {
					}
				})
			}
			hold()
			// roll the lock back rather than commit, so the queue is exactly
			// as the test left it
			panic(held)
		})
	}()
}
