package server

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
	"net/http"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
)

// What §19.11's gates in sidecar.yml answer (D-OPS-10; sidecar_config.go reads
// the file). A network is in a service's gate when the gate is enabled and the
// network is listed, or enabled and SidecarGateBucket(network) is under its
// percent: one rule and one bucket for every gate, so format 2's gate
// (EVS2-M10-05) and §6's core topic agree with the engines. A disabled service
// stays ready and answers 503 with Retry-After (WriteGateClosed), and
// `writes: false` is the incident switch.
//
// Engines cannot import server, so they read these through the root's
// sidecar.ServiceGates, which sidecarhost adapts from this reader. The sidecar
// root computes the bucket on its own, and sidecar/testdata/gates/table.yml
// holds both readers, this one and sidecartest's fake, to one table.

// The services §19.11 gates by name, as the file spells them.
const (
	SidecarGateEvs      = "evs"
	SidecarGateFormat2  = "format2"
	SidecarGateGkm      = "gkm"
	SidecarGateSockets  = "sockets"
	SidecarGateTlsedge  = "tlsedge"
	SidecarGateMxedge   = "mxedge"
	SidecarGateSmtpedge = "smtpedge"
	SidecarGateDns      = "dns"
	// DESIGN-COMPUTE §14.2's broker and orchestrator, the compute block (CSRV-M12-03): §19.11's rule that every new
	// service has a gate governs, the compute design naming none
	SidecarGateCompute = "compute"
)

// §19.11's switches, each only `enabled`.
const (
	// §6's EnableSidecarPush
	SidecarSwitchPush = "push"
	// §19.4's push sender
	SidecarSwitchWake = "wake"
	// §17's EnableBridge
	SidecarSwitchBridge = "bridge"
	// §20.9 (D-QUOTA-9): on only once M6's Gn-out registers MG6's index, and
	// never off while a team_credit balance is in window
	SidecarSwitchEscrowDrawOrder = "escrow_draw_order"
	// §8.10's contract gate (ACL-M4-01): CreateContract consults the gate its
	// process installed only while this is on
	SidecarSwitchAclContractGate = "acl_contract_gate"
	// §13.8's certs engine (QD-846): api's /tls routes and taskworker's certs
	// chains are installed only while this is on
	SidecarSwitchCerts = "certs"
)

// A network's bucket, 0 to 99: the first 8 bytes of SHA-256 over the id's 16
// bytes, big-endian, mod 100 (plan-OPS-small-readings #2). Every percent gate
// reads it, and sidecar.ServiceGateBucket computes the same; the gate table pins
// both, so a network's place in a rollout never moves between releases.
func SidecarGateBucket(networkId Id) int {
	sum := sha256.Sum256(networkId[:])
	return int(binary.BigEndian.Uint64(sum[:8]) % 100)
}

// One service's gate as one read of the file left it. The zero value and a nil
// gate are closed. Immutable once read.
type SidecarServiceGate struct {
	enabled    bool
	writes     bool
	networkIds map[Id]bool
	admitted   map[Id]bool
	percent    int
}

// A gate from its yaml: writes defaults true inside a present gate, a percent
// out of range reads 0, and an id that does not parse is skipped.
func newSidecarServiceGate(name string, y *sidecarGateYaml) *SidecarServiceGate {
	gate := &SidecarServiceGate{
		enabled:    y.Enabled,
		writes:     y.Writes == nil || *y.Writes,
		networkIds: map[Id]bool{},
		percent:    y.Percent,
	}
	if gate.percent < 0 || 100 < gate.percent {
		gate.percent = 0
	}
	for _, networkId := range parseSidecarConfigIds(name+".networks", y.Networks) {
		gate.networkIds[networkId] = true
	}
	return gate
}

// The gate's `enabled`. Off, it admits no network, listed or not.
func (self *SidecarServiceGate) Enabled() bool {
	return self != nil && self.enabled
}

// Whether the service takes writes: enabled, with `writes` left on.
func (self *SidecarServiceGate) Writes() bool {
	return self.Enabled() && self.writes
}

// Whether the network may use the service: enabled, and listed or under the
// percent by bucket.
func (self *SidecarServiceGate) Admits(networkId Id) bool {
	if !self.Enabled() {
		return false
	}
	return self.networkIds[networkId] || self.admitted[networkId] || SidecarGateBucket(networkId) < self.percent
}

// The share of networks admitted by bucket, 0 to 100.
func (self *SidecarServiceGate) Percent() int {
	if self == nil {
		return 0
	}
	return self.percent
}

// The listed networks, sorted, for an adapter that rebuilds the gate.
func (self *SidecarServiceGate) NetworkIds() []Id {
	if self == nil {
		return nil
	}
	networkIds := make([]Id, 0, len(self.networkIds)+len(self.admitted))
	for networkId := range self.admitted {
		if !self.networkIds[networkId] {
			networkIds = append(networkIds, networkId)
		}
	}
	for networkId := range self.networkIds {
		networkIds = append(networkIds, networkId)
	}
	slices.SortFunc(networkIds, func(a Id, b Id) int { return a.Cmp(b) })
	return networkIds
}

// format2's purge and drop modes. Anything but exactly `on` reads observe, so
// every failure keeps content.
type SidecarFormat2Mode string

const (
	// logs each candidate, or runs a drop job through verify, and deletes nothing
	SidecarFormat2Observe SidecarFormat2Mode = "observe"
	// deletes, after D-TEST-12's soak for purge and D-TEST-18's for drop
	SidecarFormat2On SidecarFormat2Mode = "on"
)

func parseSidecarFormat2Mode(mode string) SidecarFormat2Mode {
	if mode == string(SidecarFormat2On) {
		return SidecarFormat2On
	}
	return SidecarFormat2Observe
}

// §11.6's format 2 gate, with v1's purge and drop modes. A nil gate admits
// nothing and deletes nothing. Immutable once read.
type SidecarFormat2Gate struct {
	gate  *SidecarServiceGate
	purge SidecarFormat2Mode
	drop  SidecarFormat2Mode
}

// Whether the network's pushes may carry format 2.
func (self *SidecarFormat2Gate) Admits(networkId Id) bool {
	return self != nil && self.gate.Admits(networkId)
}

// The gate's networks and percent, as every other gate's.
func (self *SidecarFormat2Gate) Gate() *SidecarServiceGate {
	if self == nil {
		return nil
	}
	return self.gate
}

// Whether purge deletes or only logs its candidates.
func (self *SidecarFormat2Gate) Purge() SidecarFormat2Mode {
	if self == nil || self.purge != SidecarFormat2On {
		return SidecarFormat2Observe
	}
	return SidecarFormat2On
}

// Whether drop jobs delete or only verify.
func (self *SidecarFormat2Gate) Drop() SidecarFormat2Mode {
	if self == nil || self.drop != SidecarFormat2On {
		return SidecarFormat2Observe
	}
	return SidecarFormat2On
}

// §19.4's downgrade grace pass's mode (storage-grace-pass; D-OPS-23): observe logs each warning and deletion it
// would make and still writes the grace's kind and end; warn sends the warnings and queues no deletion; on does both.
// Anything but exactly warn or on, an absent key and an unreadable file among them, reads observe, so every failure
// sends nothing and deletes nothing.
type SidecarDowngradeGraceMode string

const (
	SidecarDowngradeGraceObserve SidecarDowngradeGraceMode = "observe"
	SidecarDowngradeGraceWarn    SidecarDowngradeGraceMode = "warn"
	SidecarDowngradeGraceOn      SidecarDowngradeGraceMode = "on"
)

func parseSidecarDowngradeGraceMode(mode string) SidecarDowngradeGraceMode {
	switch SidecarDowngradeGraceMode(mode) {
	case SidecarDowngradeGraceWarn:
		return SidecarDowngradeGraceWarn
	case SidecarDowngradeGraceOn:
		return SidecarDowngradeGraceOn
	default:
		return SidecarDowngradeGraceObserve
	}
}

// Whether the mode sends the warnings: warn and on.
func (self SidecarDowngradeGraceMode) Sends() bool {
	return self == SidecarDowngradeGraceWarn || self == SidecarDowngradeGraceOn
}

// Whether the mode queues the deletion: on alone.
func (self SidecarDowngradeGraceMode) Deletes() bool {
	return self == SidecarDowngradeGraceOn
}

// plan-EVSB-settle-gate's entry for one file cluster. A cluster's settle check
// passes only while every host's MinIO build equals SettlePassedBuild, which
// EVSB-M2-18 compares with admin info, so the zero value has passed nothing.
type SidecarFileCluster struct {
	// the build that passed filecluster-suite and FS-114; empty, none has
	SettlePassedBuild string
	// what §22.8's M3 hdd run measured, in drive operations a second; zero,
	// unmeasured, so evs refuses no upload on HDD grounds and drop jobs pause
	HddCapacityOps int64
}

// §19.4's downgrade grace pass's mode, observe unless the file says warn or on.
func (self *SidecarConfig) DowngradeGraceMode() SidecarDowngradeGraceMode {
	if self == nil {
		return SidecarDowngradeGraceObserve
	}
	return parseSidecarDowngradeGraceMode(string(self.downgradeGraceMode))
}

// The named service's gate. A service the file holds no gate for, or one this
// reader does not know, answers a closed gate, never nil.
func (self *SidecarConfig) Service(name string) *SidecarServiceGate {
	if gate, ok := self.serviceGates[name]; ok {
		return gate
	}
	return &SidecarServiceGate{}
}

// §11.6's format 2 gate. Never nil.
func (self *SidecarConfig) Format2() *SidecarFormat2Gate {
	if self.format2 == nil {
		return &SidecarFormat2Gate{gate: &SidecarServiceGate{}}
	}
	return self.format2
}

// Whether the named switch is on: push, wake, bridge, escrow_draw_order,
// acl_contract_gate or certs.
func (self *SidecarConfig) Switch(name string) bool {
	return self.switches[name]
}

// §6's EnableSidecarPush.
func (self *SidecarConfig) Push() bool {
	return self.Switch(SidecarSwitchPush)
}

// §19.4's push sender.
func (self *SidecarConfig) Wake() bool {
	return self.Switch(SidecarSwitchWake)
}

// §17's EnableBridge.
func (self *SidecarConfig) Bridge() bool {
	return self.Switch(SidecarSwitchBridge)
}

// §20.9's draw order (D-QUOTA-9), read at every draw and return site.
func (self *SidecarConfig) EscrowDrawOrder() bool {
	return self.Switch(SidecarSwitchEscrowDrawOrder)
}

// §8.10's contract gate, read at every CreateContract of a process that
// installed one.
func (self *SidecarConfig) AclContractGate() bool {
	return self.Switch(SidecarSwitchAclContractGate)
}

// §13.8's certs switch (QD-846), which api's and taskworker's certs installs
// follow: off, absent or unreadable on a first read, neither is installed.
func (self *SidecarConfig) Certs() bool {
	return self.Switch(SidecarSwitchCerts)
}

// Whether the file names escrow_draw_order at all, on or off. A file that names it
// off is an explicit off, which §20.9's gate refuses while a team_credit balance is
// in window (model.EscrowDrawOrderEnabled); a file that never named it leaves a
// process that never read it on in today's order.
func (self *SidecarConfig) EscrowDrawOrderNamed() bool {
	return self.escrowDrawOrderNamed
}

// §19.10: re-seed mode, after site loss only. Absent is false.
func (self *SidecarConfig) Reseed() bool {
	return self.reseed
}

// §19.10's restore hold (plan-OPS-restore-hold, QD-076): while true, api's
// public routes but its status route, the token exchange with them, answer 503
// with Retry-After, and CreateContract answers Setup; open streams, sockets and
// edges are untouched. The restore runbook sets it before the restored primary
// answers, and clears it once the api step ends.
func (self *SidecarConfig) RestoreHold() bool {
	return self.restoreHold
}

// The time from which the database lacks what was written before it was restored,
// zero where it never was (sidecar_config.go's restored_since).
func (self *SidecarConfig) RestoredSince() time.Time {
	return self.restoredSince
}

// §19.9: the metadata cluster that takes new repos. Empty, when the file names
// none, means the first cluster.
func (self *SidecarConfig) PlaceNew() string {
	return self.placeNew
}

// W1: the lb interfaces the dns edges leave out of their answers.
func (self *SidecarConfig) Drained() []string {
	return slices.Clone(self.drained)
}

// §9.10 (D-SOCK-15): the control rate and burst per process and calling client.
// ok is false when the file sets none that is positive, and the engine keeps its
// settings' own.
func (self *SidecarConfig) SocketsControlQps() (rate float64, burst int, ok bool) {
	return self.socketsRate, self.socketsBurst, self.socketsSet
}

// §6.10.1, §9.6: the urnetwork-edge platform network, when the file names one.
func (self *SidecarConfig) UrnetworkEdge() (Id, bool) {
	if self.urnetworkEdge == nil {
		return Id{}, false
	}
	return *self.urnetworkEdge, true
}

// §20.6's Empty balance (QD-639): how many evs blocks serve the env, which each
// evs process divides evs_unpaid_read_rate by. The operator sets it with
// services.yml's evs block count; no host derives it from its own view of its
// peers. ok is false when the file sets none that is at least 1: there is no
// default, and server/evshost starts no block whose gate is enabled without one.
func (self *SidecarConfig) EvsBlocks() (blocks int, ok bool) {
	return self.evsBlocks, 1 <= self.evsBlocks
}

// DESIGN-COMPUTE §48.7: when the credit-expiry terms take effect, nil while the
// file names no time and the rule is off.
func (self *SidecarConfig) ComputeCreditTerms() *time.Time {
	return self.computeCreditTerms
}

// plan-EVSB-settle-gate's entry for one cluster; an absent entry has passed
// nothing.
func (self *SidecarConfig) FileCluster(clusterId string) (SidecarFileCluster, bool) {
	cluster, ok := self.fileClusters[clusterId]
	return cluster, ok
}

// The gates open to one network, for §6's core topic and GET
// /sidecar/sync/core's gates (plan-CORE-core-hint-body #2): each per-network
// gate that admits it, in §19.11's order, then dns while it is enabled and the
// client-visible switches that are on. wake, escrow_draw_order,
// acl_contract_gate, certs, dnsedge and community_local are the server's own and
// never listed.
func (self *SidecarConfig) GatesFor(networkId Id) []string {
	gates := []string{}
	for _, name := range []string{SidecarGateEvs, SidecarGateFormat2, SidecarGateGkm, SidecarGateSockets, SidecarGateTlsedge, SidecarGateMxedge, SidecarGateSmtpedge} {
		admits := false
		if name == SidecarGateFormat2 {
			admits = self.Format2().Admits(networkId)
		} else {
			admits = self.Service(name).Admits(networkId)
		}
		if admits {
			gates = append(gates, name)
		}
	}
	if self.Service(SidecarGateDns).Enabled() {
		gates = append(gates, SidecarGateDns)
	}
	for _, name := range []string{SidecarSwitchPush, SidecarSwitchBridge} {
		if self.Switch(name) {
			gates = append(gates, name)
		}
	}
	return gates
}

// DESIGN-COMPUTE §16.6's authorization features (CACL-M11-03): a network
// turns one on at a base, which api refuses (feature_unsupported) unless every
// service serving the network implements it, and GET /sidecar/sync/core names
// what they all implement. The services are those that read a network's
// authorization log beside its devices, §16.6's last row: api (its verifier,
// compiler and exchange), evs, gkm, mxedge and the broker, whose gate is
// compute. sidecar.yml's auth_features names what each one implements, by
// feature name, once every host of it runs a release that does:
//
//	auth_features: {api: [agent_repos], evs: [agent_repos], gkm: [agent_repos], mxedge: [], compute: []}
//
// None by default: a service the file names nothing for implements nothing,
// so until operations name each one every turning-on is refused, the closed
// direction. api's own entry is held to this process's release as well
// (sidecar.AuthFeaturesImplemented), so a feature its build lacks is never
// named, whatever the file says. A gate that does not admit the network does
// not serve it and is not counted; one that comes to admit it later must
// implement the network's features by then, which is operations' to keep.

// api's name in auth_features, beside the gates' (it is no gate of the file).
const SidecarAuthFeatureServiceApi = "api"

// The services auth_features names, api first and then the gates that read
// the log, in that order.
var sidecarAuthFeatureServices = []string{SidecarAuthFeatureServiceApi, SidecarGateEvs, SidecarGateGkm, SidecarGateMxedge, SidecarGateCompute}

// A test's stand-in for this process's release's features, nil for the real
// ones (Testing_SetSidecarAuthFeaturesImplemented).
var testingSidecarAuthFeaturesImplemented atomic.Pointer[sidecar.AuthFeature]

// The features this process's release implements.
func sidecarAuthFeaturesImplemented() sidecar.AuthFeature {
	if features := testingSidecarAuthFeaturesImplemented.Load(); features != nil {
		return *features
	}
	return sidecar.AuthFeaturesImplemented()
}

// Stands features in for this process's release's in AuthFeaturesFor until the
// returned function runs. Tests only: api's own verifier still holds every base
// to the release's real features.
func Testing_SetSidecarAuthFeaturesImplemented(features sidecar.AuthFeature) func() {
	testingSidecarAuthFeaturesImplemented.Store(&features)
	return func() {
		testingSidecarAuthFeaturesImplemented.Store(nil)
	}
}

// auth_features as the file spells it, by service: a service that reads no
// log, or a name that is no feature's, is skipped and logged, so one bad entry
// costs only itself and implements nothing.
func parseSidecarAuthFeatures(y map[string][]string) map[string]sidecar.AuthFeature {
	features := map[string]sidecar.AuthFeature{}
	for service, names := range y {
		if !slices.Contains(sidecarAuthFeatureServices, service) {
			glog.Errorf("[sidecar]%s names auth_features for %s, which reads no authorization log\n", sidecarConfigResourceName, service)
			continue
		}
		for _, name := range names {
			feature, err := sidecar.ParseAuthFeature(name)
			if err != nil {
				glog.Errorf("[sidecar]%s names an auth_features entry for %s that is no feature\n", sidecarConfigResourceName, service)
				continue
			}
			features[service] |= feature
		}
	}
	return features
}

// The features auth_features names for one service, none for one it does not
// name.
func (self *SidecarConfig) ServiceAuthFeatures(service string) sidecar.AuthFeature {
	return self.authFeatures[service]
}

// The authorization features every service serving the network implements:
// api's, held to this process's release, and each log-reading gate's that
// admits the network, intersected. None by default; see above.
func (self *SidecarConfig) AuthFeaturesFor(networkId Id) sidecar.AuthFeature {
	features := self.authFeatures[SidecarAuthFeatureServiceApi] & sidecarAuthFeaturesImplemented()
	for _, service := range sidecarAuthFeatureServices[1:] {
		if self.Service(service).Admits(networkId) {
			features &= self.authFeatures[service]
		}
	}
	return features
}

// Answers a request a closed gate refuses: 503, with Retry-After in whole
// seconds, the reread interval when retryAfter is not positive. A closed
// service stays ready, so warpctl does not revert it (§19.11).
func WriteGateClosed(w http.ResponseWriter, retryAfter time.Duration) {
	if retryAfter <= 0 {
		retryAfter = defaultSidecarConfigReader.settings.RereadInterval
	}
	seconds := max(int(math.Ceil(retryAfter.Seconds())), 1)
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	w.WriteHeader(http.StatusServiceUnavailable)
}
