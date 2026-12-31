package model

// Unique-exit hosted proxies (HOSTED-PROXY-UNIQUE-EXIT.md). A network that
// creates a hosted proxy with `proxy_config.unique_exit` gets a proxy pinned to
// one provider whose egress is unused by the network's other unique-exit
// proxies. N such proxies are N simultaneous, pairwise distinct exit IPs.
//
// The owner's decisions (2026-11-05), all binding here:
//   - the exit IP is never exposed: the customer sees an opaque exit_id (the
//     assignment id), the exit's country, region and city, exit_since and a
//     state;
//   - Pro only, inside the unchanged hosted proxy caps;
//   - uniqueness is the exact IPv4 address or the IPv6 /64, by a keyed hash;
//     the address itself is never stored;
//   - at most UniqueExitSettings.PinsPerProvider live pins per provider across
//     networks (3);
//   - replacement is automatic after a 120 s grace for a lost provider, and
//     immediate for a bad verdict or a key collision, capped at 6 an hour per
//     proxy and 10% an hour per network; `manual` holds the exit until the
//     customer rotates it;
//   - a slot-like provider (a proxy miner's exits share one connection
//     address) counts only once its key was stable across 2 probes;
//   - a pinned proxy gives at most half its provider's estimated throughput
//     (proxy/proxy_unique_exit.go).
//
// Who writes what:
//   - the api creates assignments (auth-client) and rotates them;
//   - the egress location ingest stores each provider's egress key;
//   - the proxy device confirms its exit through its own tunnel and reports
//     failures;
//   - the taskworker sweeper replaces failed exits and keeps the rest honest.
//
// Every writer of a live key first takes that (network, key)'s advisory lock,
// and a pin first takes its provider's lock. Both are tried, never waited for:
// a main-pool transaction may wait at most PgLockTimeout (2 s) for any lock,
// and a burst of creates for one network must not queue behind each other. A
// busy candidate is skipped, a busy key update waits for the next pass. With
// the key held, an insert can meet only committed rows, so ON CONFLICT never
// waits either. The partial unique index on (network_id, egress_key) is the
// backstop: Postgres refuses a second live assignment of a key whatever any
// code path does.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

const (
	UniqueExitReplaceAuto   = "auto"
	UniqueExitReplaceManual = "manual"
	// Strict is manual that fails closed (HOSTED-PROXY-RESIDENTIAL-LOCK.md):
	// the exit is never moved but by rotate-exit, a changed address holds it
	// rather than updating it, and the device carries traffic only while its
	// last confirm through its own tunnel matched the pinned address.
	UniqueExitReplaceStrict = "strict"
)

// uniqueExitHolds reports whether a replace mode holds a failed exit for the
// customer rather than moving it.
func uniqueExitHolds(replaceMode string) bool {
	return replaceMode == UniqueExitReplaceManual || replaceMode == UniqueExitReplaceStrict
}

// The states a customer sees (ProxyExit.State).
const (
	ProxyExitStateAssigned  = "assigned"
	ProxyExitStateReplacing = "replacing"
	ProxyExitStateNoSupply  = "no_supply"
	// a strict proxy's new exit, after a create or a rotate, that its device
	// has not confirmed yet: it carries no traffic until the first confirm
	// (proxyExitApiState)
	ProxyExitStatePending = "pending"
)

// The states of an assignment row. Pending and active hold the network's key;
// replacing is a proxy still pinned to an exit that failed, waiting for a
// replacement (over a cap, without supply, or in manual mode).
const (
	proxyExitAssignmentPending   = "pending"
	proxyExitAssignmentActive    = "active"
	proxyExitAssignmentReplacing = "replacing"
	proxyExitAssignmentReleased  = "released"
)

// The state of an idle auto proxy whose exit failed (proxy_unique_exit.state,
// never an api state): its exit is held, which takes no pin and draws
// nothing, until the proxy is used again (UniqueExitSettings.IdleParkAfter,
// AllocateParkedProxyExit). The api reads it as replacing, with the failure as
// its reason (proxyExitApiState).
const proxyUniqueExitStateParked = "parked"

// Failure and release reasons.
const (
	ProxyExitReasonOffline      = "offline"
	ProxyExitReasonUnreachable  = "unreachable"
	ProxyExitReasonVerdict      = "verdict"
	ProxyExitReasonCollision    = "collision"
	ProxyExitReasonRotate       = "rotate"
	ProxyExitReasonProxyRemoved = "proxy_removed"
	// held for the replacement caps; as an exit's failure, a pending pin
	// past UniqueExitSettings.PendingPinHold whose device confirmed it only
	// once its provider was full (claimProxyExitPinSlotInTx)
	ProxyExitReasonCap      = "cap"
	ProxyExitReasonNoSupply = "no_supply"
	ProxyExitReasonManual   = "manual"
	// the exit no longer passes the proxy's exit_class: its egress or its
	// connection address is not residential, or its class is stale
	ProxyExitReasonExitClass = "exit_class"
	// a strict proxy's exit answered from another address than the one it
	// was pinned to
	ProxyExitReasonIpChanged = "ip_changed"
	// the release of a parked proxy's exit when the proxy is used again
	// (AllocateParkedProxyExit). The failure it was parked with stays its
	// failing reason
	ProxyExitReasonParked = "parked"
)

// The failures that count against the replacement caps. A rotate is the
// customer's own and has its own rate limit; a removed proxy is not a failure.
// Nor is the release of a parked proxy's exit: the caps count failures as they
// happen, and a parked proxy's failure was decided while it was idle, with no
// replacement to count.
var proxyExitFailureReasons = []string{
	ProxyExitReasonOffline,
	ProxyExitReasonUnreachable,
	ProxyExitReasonVerdict,
	ProxyExitReasonCollision,
	ProxyExitReasonExitClass,
}

// ProxyExit is a unique-exit proxy's exit, as the api reports it. There is
// deliberately no address: providers' IPs are not published.
type ProxyExit struct {
	// ExitId is opaque and stable while the proxy keeps one exit.
	ExitId      *server.Id `json:"exit_id,omitempty"`
	CountryCode string     `json:"country_code,omitempty"`
	Region      string     `json:"region,omitempty"`
	City        string     `json:"city,omitempty"`
	ExitSince   *time.Time `json:"exit_since,omitempty"`
	// assigned, replacing or no_supply; a strict proxy also pending
	// (proxyExitApiState)
	State string `json:"state"`
	// why a proxy is replacing or without supply, e.g. offline, cap, manual
	StateReason string `json:"state_reason,omitempty"`
	ReplaceMode string `json:"replace_mode"`
	// the class the proxy's exits must have (ProxyConfig.ExitClass), empty
	// for any
	ExitClass string `json:"exit_class,omitempty"`
}

// The tunables, one default in one place (connect/CODESTYLE.md "Tunables live
// in settings").
type UniqueExitSettings struct {
	// live unique-exit pins one provider may carry across all networks: its
	// slots. A confirmed (active) pin holds one, and so does a pending pin for
	// PendingPinHold after it was assigned, and a strict proxy's held
	// confirmed exit for StrictHeldReserve after it went down
	PinsPerProvider int
	// how long a pending pin, which its device has not confirmed, holds one
	// of its provider's slots (proxyExitSlotCountsSql). Past it the pin holds
	// none, so proxies that never load their device cannot keep a scarce
	// provider full; the pin stays the proxy's, and its device's first
	// confirm takes a slot then if the provider has one, or loses the exit
	// (claimProxyExitPinSlotInTx). A device that loads confirms at its first
	// poll. One that cannot reports its exit unreachable after
	// UnreachableConfirmFailures polls, each at most a poll interval, its
	// jitter and the 20 s echo (under 2 minutes for 3), and the sweep moves or
	// holds the exit at its next pass (SweepInterval) once the
	// ReplacementGrace has passed: a loaded device's pending pin is decided
	// within about 5 minutes. The slowest first confirms seen on Main
	// (2026-12-13) took 4 minutes. 15 minutes is three times that bound, and
	// also covers a customer who starts using a new proxy a few minutes after
	// creating it. A device's own exit (client_unique_exit_model.go), which
	// nothing confirms, holds its slot while it is pending. Non-positive: a
	// pending pin always holds its slot
	PendingPinHold time.Duration
	// how long a strict proxy's confirmed exit, held while it is down
	// (offline, unreachable, a bad verdict, a changed address, ...), keeps
	// its slot on its provider, from when it went down (failing_since): other
	// networks' draws cannot take the slot, so the same address reopens for
	// the proxy when it answers again (owner decision, 2026-12-13: "Reserve
	// for 24 h"). Past it the held exit takes no slot. It still reopens if its
	// address answers while its provider has a slot free, which another
	// network usually takes first, and otherwise stays held, with its failure
	// as the reason, until the customer rotates it. A held exit that was never
	// confirmed, and a held auto or manual exit, take no slot.
	// Non-positive reserves nothing
	StrictHeldReserve time.Duration
	// an auto proxy that carried no traffic and had no connect for this long
	// is idle: when its exit fails, the sweep parks it (holds its exit, with
	// no pin and no draw) instead of pinning it a new exit, and the held lane
	// parks an idle held proxy instead of searching for it again. A parked
	// proxy gets its new exit when its device next asks for one
	// (AllocateParkedProxyExit), which a device does as it loads, or when the
	// held lane sees it in use again. The markers, network_client
	// contract_time (its traffic's contracts) and auth_time (its creation, or
	// a connect of one of its clients), are each written at most once an hour,
	// so the window must be many hours. A day keeps a proxy used once a day on
	// eager replacements. On Main (2026-12-13) every pin of an unlocked auto
	// proxy on a full residential provider was on a proxy idle more than a
	// day, and of proxies used within a day 97% of pins were confirmed.
	// Non-positive parks nothing
	IdleParkAfter time.Duration
	// how long a lost provider may be away before its proxies are moved
	ReplacementGrace time.Duration
	// automatic replacements per proxy per hour
	MaxReplacementsPerProxyPerHour int
	// of a network's unique-exit proxies, the share that may be replaced
	// automatically per hour (at least one)
	MaxNetworkReplacementFractionPerHour float64
	// a proxy is not pinned again to a provider it left within this
	ReleasedProviderExclusion time.Duration
	// a held proxy (auto mode, waiting on a cap or on supply) is retried at
	// most this often: each retry may draw from find-providers2, and a
	// network's held proxies must not draw on every pass
	HeldRetryInterval time.Duration
	// a proxy held because its last replacement search found no unique exit
	// waits, before the next search, as long as it has been held so far: at
	// least HeldRetryInterval and at most this. Searches that find nothing
	// then back off geometrically instead of filling every pass (1,000-1,850
	// per pass on 11-15), and a unique exit that appears is still taken
	// within this bound. Zero or less turns the back-off off: every held
	// proxy waits HeldRetryInterval
	HeldNoSupplyRetryMaxInterval time.Duration
	// a provider's egress key older than this is not trusted for allocation
	EgressKeyMaxAge time.Duration
	// a provider whose connected address carries at least this many connected
	// clients is slot-like, and needs StableProbeCount consecutive probes with
	// one key
	SharedAddressSlotThreshold int
	StableProbeCount           int
	// providers asked of find-providers2 per draw, and draws per allocation
	CandidateCount int
	CandidateDraws int
	// the device re-confirms its exit this often, and polls its assignment
	// this often
	ConfirmInterval        time.Duration
	AssignmentPollInterval time.Duration
	// an auto proxy's loaded device checks a held exit this often: the check
	// that finds the exit answering again gives it back to the proxy
	// (ConfirmProxyExitKeys). Its cost is a strict confirm's. Non-positive
	// checks at every poll
	HeldConfirmInterval time.Duration
	// a strict proxy's device re-confirms its exit this often instead while
	// the proxy is in use (StrictInUseWindow), and at every poll while its
	// gate is closed. The default is the poll interval, so every poll of a
	// proxy in use confirms: a changed address carries traffic at most one
	// poll (AssignmentPollInterval and its jitter, under 19 s) plus the
	// confirm itself. Its cost is one echo through the tunnel and one row
	// write per confirm, about 10 kB of the network's data. Non-positive
	// confirms at every poll.
	StrictConfirmInterval time.Duration
	// a strict proxy that is not in use is confirmed this often: it sends
	// nothing, and its first traffic makes the next poll confirm. Its device
	// is held up to 45 minutes past its last traffic, and at the short
	// interval that quiet time would cost four times as much. Non-positive
	// confirms at every poll.
	StrictQuietConfirmInterval time.Duration
	// a strict proxy is in use for this long after its last user activity,
	// and always until the first confirm after it. Long enough that a
	// session with a pause between requests is checked through its pauses.
	// Non-positive keeps only the confirm after the activity.
	StrictInUseWindow time.Duration
	// the most locations one proxy's exit_location_ids may name
	MaxExitLocationIds int
	// consecutive failed confirms before the device reports its exit
	// unreachable
	UnreachableConfirmFailures int
	// a pinned proxy's throughput, as a share of its provider's estimate
	ThroughputShare float64
	// rotate-exit limits per proxy, and per device for a device's own exit
	// (client_unique_exit_model.go)
	RotateMinInterval time.Duration
	RotatesPerDay     int
	// a device's new exits, a first one or a move to another location or
	// exit class (SetClientExit): at most one per this interval and this
	// many a UTC day, so setting and releasing cannot cycle exits past the
	// rotate limits. An interval under a second is one second.
	ClientExitSetMinInterval time.Duration
	ClientExitSetsPerDay     int
	// how long a released assignment is kept. The sweeper strips its exit
	// right after the release (stripReleasedProxyExits): it keeps only the
	// account, the device, the provider, its times and its reasons, for the
	// provider exclusion (ReleasedProviderExclusion), the replacement caps and
	// an abuse report about the exit, and is deleted at this age. At least the
	// exclusion, which reads the released rows (owner decision, 2026-12-12:
	// "25 h, key and place gone")
	ReleasedRetention time.Duration
	// the wait between one run of a sweeper lane and the next, the health
	// pass's and the held lane's alike
	SweepInterval time.Duration
	// the most assignments one run of the health pass walks (at least one).
	// Large enough that one run walks every pending and active exit (13,400 on
	// Main on 2026-12-04, about 0.2 ms each without a search), so an exit is
	// checked about every SweepInterval plus a few seconds
	SweepBatchSize int
	// the most assignments one run of the held lane walks (at least one). Its
	// runs are bounded by their searches' time well before this
	HeldSweepBatchSize int
	// the assignments a walk reads, and snapshots the provider signals of, at
	// a time (at least one)
	SweepPageSize int
	// a run's bound, its task's MaxTime, and the time its walk may take within
	// that bound, for both lanes. A walk that reaches its time ends the run
	// through its Post, which schedules the next run from where this one
	// stopped, so a pass longer than one run still reaches the newest
	// assignments; the rest of the bound is for the in-flight assignment and
	// the run's cleanup. A walk time of zero or less walks one assignment a
	// run
	SweepMaxTime  time.Duration
	SweepWalkTime time.Duration
	// how often the sweeper recomputes the supply gauge
	SupplyGaugeInterval time.Duration
}

func DefaultUniqueExitSettings() *UniqueExitSettings {
	return &UniqueExitSettings{
		PinsPerProvider:                      3,
		PendingPinHold:                       15 * time.Minute,
		StrictHeldReserve:                    24 * time.Hour,
		IdleParkAfter:                        24 * time.Hour,
		ReplacementGrace:                     120 * time.Second,
		MaxReplacementsPerProxyPerHour:       6,
		MaxNetworkReplacementFractionPerHour: 0.10,
		ReleasedProviderExclusion:            24 * time.Hour,
		HeldRetryInterval:                    5 * time.Minute,
		HeldNoSupplyRetryMaxInterval:         30 * time.Minute,
		EgressKeyMaxAge:                      24 * time.Hour,
		SharedAddressSlotThreshold:           10,
		StableProbeCount:                     2,
		CandidateCount:                       128,
		CandidateDraws:                       3,
		ConfirmInterval:                      30 * time.Minute,
		AssignmentPollInterval:               15 * time.Second,
		HeldConfirmInterval:                  time.Minute,
		StrictConfirmInterval:                15 * time.Second,
		StrictQuietConfirmInterval:           time.Minute,
		StrictInUseWindow:                    10 * time.Minute,
		MaxExitLocationIds:                   64,
		UnreachableConfirmFailures:           3,
		ThroughputShare:                      0.5,
		RotateMinInterval:                    time.Minute,
		RotatesPerDay:                        60,
		ClientExitSetMinInterval:             10 * time.Second,
		ClientExitSetsPerDay:                 200,
		ReleasedRetention:                    25 * time.Hour,
		SweepInterval:                        30 * time.Second,
		SweepBatchSize:                       100000,
		HeldSweepBatchSize:                   10000,
		SweepPageSize:                        500,
		SweepMaxTime:                         10 * time.Minute,
		SweepWalkTime:                        8 * time.Minute,
		SupplyGaugeInterval:                  10 * time.Minute,
	}
}

var uniqueExitSettingsOverride atomic.Pointer[UniqueExitSettings]

func GetUniqueExitSettings() *UniqueExitSettings {
	if settings := uniqueExitSettingsOverride.Load(); settings != nil {
		return settings
	}
	return DefaultUniqueExitSettings()
}

func Testing_SetUniqueExitSettings(settings *UniqueExitSettings) func() {
	previous := uniqueExitSettingsOverride.Swap(settings)
	return func() {
		uniqueExitSettingsOverride.Store(previous)
	}
}

var (
	proxyUniqueExitAllocations = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "urnetwork_proxy_unique_exit_allocations_total",
		Help: "Unique-exit allocations by result: assigned, no_supply, collision_retry for a candidate another allocation took first, or returned for a held exit given back to its proxy. no_supply alone has the country it was asked in, a two-letter code or other",
	}, []string{"result", "country"})
	proxyUniqueExitReplacements = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "urnetwork_proxy_unique_exit_replacements_total",
		Help: "Unique-exit proxies moved to a new exit, by reason",
	}, []string{"reason"})
	proxyUniqueExitConfirms = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "urnetwork_proxy_unique_exit_confirm_total",
		Help: "Exit confirms through a unique-exit proxy's tunnel, by result: match, changed_unique, changed_collision, changed_held, stale, or full for a pending pin past its hold whose provider had no slot left",
	}, []string{"result"})
	proxyUniqueExitAssignments = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "urnetwork_proxy_unique_exit_assignments",
		Help: "Unique-exit assignments that are not released, by state, as the sweeper last saw them",
	}, []string{"state"})
	proxyUniqueExitSupplyKeys = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "urnetwork_proxy_unique_exit_supply_keys",
		Help: "Distinct fresh provider egress keys by country, before find-providers2's gates, liveness and the pin cap: an upper bound on the unique exits one network could hold there",
	}, []string{"country"})
	proxyUniqueExitAssignmentLifetime = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "urnetwork_proxy_unique_exit_assignment_lifetime_seconds",
		Help:    "How long a unique-exit assignment lived, observed when it is released",
		Buckets: prometheus.ExponentialBuckets(60, 4, 8),
	})
	// the sweep runs on any one taskworker replica, so its gauges are read
	// only from the replica whose snapshot is fresh
	proxyUniqueExitSweepSnapshot = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "urnetwork_proxy_unique_exit_sweep_snapshot_timestamp_seconds",
		Help: "Unix time this replica last set the unique-exit assignment gauges",
	})
	proxyUniqueExitSupplySnapshot = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "urnetwork_proxy_unique_exit_supply_snapshot_timestamp_seconds",
		Help: "Unix time this replica last set the unique-exit supply gauges",
	})
)

func init() {
	prometheus.MustRegister(
		proxyUniqueExitAllocations,
		proxyUniqueExitReplacements,
		proxyUniqueExitConfirms,
		proxyUniqueExitAssignments,
		proxyUniqueExitSupplyKeys,
		proxyUniqueExitAssignmentLifetime,
		proxyUniqueExitSweepSnapshot,
		proxyUniqueExitSupplySnapshot,
	)
}

// The egress key

const (
	uniqueExitKeyDomainV4 = "urnetwork/unique-exit-ipv4/v1"
	uniqueExitKeyDomainV6 = "urnetwork/unique-exit-ipv6-64/v1"
)

// The secrets unique exits are keyed with (provider sweep Q5), in their
// own scoped vault file, which only the services that key exits hold: those
// that store a probe's key and the proxy, which confirms its exit:
//
//	# unique_exit.yml
//	egress_key_secrets:
//	  - <base64 32 bytes>   # keys every new unique-exit key
//	  - <base64 32 bytes>   # also accepted, only during a cutover
//
// A cutover lists [old, new] until every process has restarted onto both,
// then [new, old] until every stored key is the new one, then [new]. A stored
// key equal to an address's key under any listed secret is that address.
//
// Without unique_exit.yml, verify.yml's egress hash key keys exits, as before
// the split, and a deployment with neither falls back to the server's address
// pepper. A unique_exit.yml that is present but cannot be read or is malformed
// is refused: no process may key exits differently from the others. The keys
// are under their own domains, so a unique-exit key never equals a verify
// index entry.
var uniqueExitKeySecretsFromVault = sync.OnceValue(func() [][]byte {
	res, err := server.ScopedVault.SimpleResource("unique_exit.yml")
	switch {
	case err == nil:
		var conf struct {
			EgressKeySecrets []string `yaml:"egress_key_secrets"`
		}
		res.UnmarshalYaml(&conf)
		secrets, err := decodeUniqueExitKeySecrets(conf.EgressKeySecrets)
		if err != nil {
			panic(fmt.Errorf("unique_exit.yml: %w", err))
		}
		glog.Infof("[upe]unique-exit keys from unique_exit.yml: %d secrets\n", len(secrets))
		return secrets
	case !errors.Is(err, server.ErrResourceNotFound):
		panic(err)
	}
	res, err = server.ScopedVault.SimpleResource("verify.yml")
	if err != nil {
		glog.Infof("[upe]unique-exit keys from the address pepper: no unique_exit.yml or verify.yml\n")
		return nil
	}
	var conf struct {
		EgressHashKey string `yaml:"egress_hash_key"`
	}
	res.UnmarshalYaml(&conf)
	key, err := base64.StdEncoding.DecodeString(conf.EgressHashKey)
	if err != nil || len(key) != 32 {
		glog.Infof("[upe]unique-exit keys from the address pepper: verify.yml has no egress hash key\n")
		return nil
	}
	glog.Infof("[upe]unique-exit keys from verify.yml's egress hash key\n")
	return [][]byte{key}
})

// The listed secrets, primary first: one or two, each base64 of 32 bytes, no
// two the same.
func decodeUniqueExitKeySecrets(encoded []string) ([][]byte, error) {
	if len(encoded) == 0 || 2 < len(encoded) {
		return nil, fmt.Errorf("egress_key_secrets lists %d secrets, not one or two", len(encoded))
	}
	secrets := make([][]byte, 0, len(encoded))
	for i, value := range encoded {
		secret, err := base64.StdEncoding.DecodeString(value)
		if err != nil || len(secret) != 32 {
			return nil, fmt.Errorf("egress_key_secrets[%d] is not base64 of 32 bytes", i)
		}
		for _, other := range secrets {
			if bytes.Equal(other, secret) {
				return nil, fmt.Errorf("egress_key_secrets[%d] repeats a secret", i)
			}
		}
		secrets = append(secrets, secret)
	}
	return secrets, nil
}

var uniqueExitKeySecretsOverride atomic.Pointer[[][]byte]

func uniqueExitKeySecrets() [][]byte {
	if secrets := uniqueExitKeySecretsOverride.Load(); secrets != nil {
		return *secrets
	}
	return uniqueExitKeySecretsFromVault()
}

// Testing_SetUniqueExitKeySecret keys exits with one secret.
func Testing_SetUniqueExitKeySecret(secret []byte) func() {
	return Testing_SetUniqueExitKeySecrets(secret)
}

// Testing_SetUniqueExitKeySecrets keys exits with the first secret and
// accepts the others, as a cutover's unique_exit.yml does.
func Testing_SetUniqueExitKeySecrets(secrets ...[]byte) func() {
	previous := uniqueExitKeySecretsOverride.Swap(&secrets)
	return func() {
		uniqueExitKeySecretsOverride.Store(previous)
	}
}

// UniqueExitEgressKey is what makes two exits the same exit: the exact IPv4
// address, or the IPv6 /64, since a residential IPv6 host rotates addresses
// inside its /64. Providers behind one address (a farm) share a key, so the
// allocator gives a network at most one of them. It is the key under the
// primary secret, the one every stored key is written with.
func UniqueExitEgressKey(ip netip.Addr) []byte {
	return UniqueExitEgressKeys(ip)[0]
}

// UniqueExitEgressKeys is the address's key under every listed secret, the
// primary first. During a cutover a stored key equal to any of them is the
// same address.
func UniqueExitEgressKeys(ip netip.Addr) [][]byte {
	ip = ip.Unmap()
	domain := uniqueExitKeyDomainV4
	subject := ip
	if ip.Is6() {
		domain = uniqueExitKeyDomainV6
		subject = netip.PrefixFrom(ip, 64).Masked().Addr()
	}
	secrets := uniqueExitKeySecrets()
	if len(secrets) == 0 {
		peppered := server.ClientIpHashForAddrPrefix(subject, 32, 64)
		h := sha256.New()
		h.Write([]byte(domain))
		h.Write(peppered[:])
		return [][]byte{h.Sum(nil)}
	}
	keys := make([][]byte, 0, len(secrets))
	for _, secret := range secrets {
		h := hmac.New(sha256.New, secret)
		h.Write([]byte(domain))
		h.Write(subject.AsSlice())
		keys = append(keys, h.Sum(nil))
	}
	return keys
}

// The index of key among keys, -1 when it is none of them.
func uniqueExitKeyIndex(keys [][]byte, key []byte) int {
	for i, candidate := range keys {
		if bytes.Equal(candidate, key) {
			return i
		}
	}
	return -1
}

// SetProviderEgressKey stores the keyed egress of a probe with its address
// unclassified (SetProviderEgressKeyAndClass, proxy_exit_class_model.go), so
// the residential lock never admits it. The location ingest classifies every
// address it stores.
func SetProviderEgressKey(ctx context.Context, clientId server.Id, exitIp netip.Addr, observedAt time.Time) {
	SetProviderEgressKeyAndClass(ctx, clientId, exitIp, ProviderEgressClassUnclassified, 0, observedAt)
}

// Candidates

// A UniqueExitCandidateSource draws providers in rank order. Production uses
// find-providers2's quality bucket: providers whose latest egress health run
// passed, with blackhole and TLS-authentication verdicts excluded. A Quality
// draw short of count borrows Speed and then Online providers, which need no
// subscriber classification (arindbctl/ARINDB.md, "Boundary with FP2 and
// fallback behavior"), so only exitClass keeps a draw residential. The draw
// follows the plan of the proxy's network, as its device's discovery does
// (FindProviders2WithQualityPool): without UR Pro or an Embed plan it starts
// at Speed. Like every lookup it draws modern providers only
// (FindProviders2ForLookup). The draw is strict: it answers only from the
// locations its specs name. find-providers2's location fallback answers a
// city or region published without supply from its region or country, which
// suits a window that redraws, but an exit is pinned, and one from outside
// the named states would carry the proxy's traffic from somewhere the
// customer did not ask for (filterUniqueExitCandidates does not check the
// place).
type UniqueExitCandidateSource func(
	clientSession *session.ClientSession,
	specs []*ProviderSpec,
	excludeClientIds []server.Id,
	count int,
	exitClass string,
) ([]*FindProvidersProvider, error)

func findProvidersUniqueExitCandidates(
	clientSession *session.ClientSession,
	specs []*ProviderSpec,
	excludeClientIds []server.Id,
	count int,
	exitClass string,
) ([]*FindProvidersProvider, error) {
	var usLocationId *server.Id
	if locationId, ok := countryCodeLocationIds()["us"]; ok {
		usLocationId = &locationId
	}
	result, err := FindProviders2(
		FindProviders2ForLookup(&FindProviders2Args{
			Specs:            uniqueExitDrawSpecs(specs, usLocationId),
			Count:            count,
			ExcludeClientIds: excludeClientIds,
			RankMode:         RankModeQuality,
			ExitClass:        exitClass,
			Strict:           true,
		}, clientSession, FindProviders2LookupHosted),
		clientSession,
	)
	if err != nil {
		return nil, err
	}
	return result.Providers, nil
}

// The specs a redraw that no caller asks reads (the sweeper's): a
// best-available spec is drawn in the country of the exit it replaces, a
// provider's place, which its assignment keeps. A device's best available is
// kept as itself, never as its caller's country (owner, 2026-12-10: a client
// that does not provide keeps no location), so this is the country a device's
// exit was drawn in, and for a hosted proxy the US its best available reads.
// An exit without a country, or a country without a location, leaves the
// specs as they are.
func uniqueExitSpecsInCountryOf(specs []*ProviderSpec, countryCode string, countryLocationIds map[string]server.Id) []*ProviderSpec {
	countryLocationId, ok := countryLocationIds[strings.ToLower(strings.TrimSpace(countryCode))]
	if !ok {
		return specs
	}
	drawSpecs := make([]*ProviderSpec, 0, len(specs))
	for _, spec := range specs {
		if spec != nil && spec.BestAvailable {
			locationId := countryLocationId
			drawSpecs = append(drawSpecs, &ProviderSpec{LocationId: &locationId})
			continue
		}
		drawSpecs = append(drawSpecs, spec)
	}
	return drawSpecs
}

// The specs a unique exit's draw reads: its location's, with best available
// read as the US country (usLocationId; nil keeps the spec), the country
// best available read before it learned the caller's own
// (network_client_location_best_available.go). One proxy is drawn under the
// customer's session by its create and its rotate, and under one without an
// address by the sweeper, so the caller's country would give a proxy exits
// in two countries; as for every hosted proxy, whose device discovers without
// an address, best available is the US whoever asks.
func uniqueExitDrawSpecs(specs []*ProviderSpec, usLocationId *server.Id) []*ProviderSpec {
	drawSpecs := make([]*ProviderSpec, 0, len(specs))
	for _, spec := range specs {
		if spec != nil && spec.BestAvailable && usLocationId != nil {
			drawSpecs = append(drawSpecs, &ProviderSpec{LocationId: usLocationId})
			continue
		}
		drawSpecs = append(drawSpecs, spec)
	}
	return drawSpecs
}

var uniqueExitCandidateSourceLock sync.Mutex
var uniqueExitCandidateSource UniqueExitCandidateSource = findProvidersUniqueExitCandidates

func getUniqueExitCandidateSource() UniqueExitCandidateSource {
	uniqueExitCandidateSourceLock.Lock()
	defer uniqueExitCandidateSourceLock.Unlock()
	return uniqueExitCandidateSource
}

func Testing_SetUniqueExitCandidateSource(source UniqueExitCandidateSource) func() {
	uniqueExitCandidateSourceLock.Lock()
	defer uniqueExitCandidateSourceLock.Unlock()
	previous := uniqueExitCandidateSource
	uniqueExitCandidateSource = source
	return func() {
		uniqueExitCandidateSourceLock.Lock()
		defer uniqueExitCandidateSourceLock.Unlock()
		uniqueExitCandidateSource = previous
	}
}

var errUniqueExitNamedProvider = errors.New("A unique exit picks its own provider: use a country, region, city, group or best available location.")

// UniqueExitProviderSpecs turns a proxy's location into the provider specs its
// exits are drawn from. A location naming one provider is refused: the
// allocator, not the caller, picks a unique exit's provider.
func UniqueExitProviderSpecs(location *sdk.ConnectLocation) ([]*ProviderSpec, error) {
	if location == nil || location.ConnectLocationId == nil {
		return nil, errors.New("Invalid location")
	}
	locationId := location.ConnectLocationId
	switch {
	case locationId.ClientId != nil:
		return nil, errUniqueExitNamedProvider
	case locationId.LocationGroupId != nil:
		groupId := server.RequireIdFromBytes(locationId.LocationGroupId.Bytes())
		return []*ProviderSpec{{LocationGroupId: &groupId}}, nil
	case locationId.LocationId != nil:
		id := server.RequireIdFromBytes(locationId.LocationId.Bytes())
		return []*ProviderSpec{{LocationId: &id}}, nil
	case locationId.BestAvailable:
		return []*ProviderSpec{{BestAvailable: true}}, nil
	}
	return nil, errors.New("Invalid location")
}

// UniqueExitLocationSpecs turns a proxy's exit_location_ids into the provider
// specs its exits are drawn from: any of the named countries, regions or
// cities, for example the states of a coast. Each id must name a location, one
// whose row was merged away the one it was merged into, and at most
// MaxExitLocationIds may be given.
func UniqueExitLocationSpecs(ctx context.Context, locationIds []server.Id, settings *UniqueExitSettings) ([]*ProviderSpec, error) {
	if len(locationIds) == 0 {
		return nil, errors.New("exit_location_ids names no location.")
	}
	if settings.MaxExitLocationIds < len(locationIds) {
		return nil, fmt.Errorf("exit_location_ids may name at most %d locations.", settings.MaxExitLocationIds)
	}
	locations := GetLocations(ctx, locationIds)
	seen := map[server.Id]bool{}
	specs := make([]*ProviderSpec, 0, len(locationIds))
	for _, locationId := range locationIds {
		location, ok := locations[locationId]
		if !ok || location == nil {
			return nil, fmt.Errorf("exit_location_ids names an unknown location: %s.", locationId)
		}
		if !seen[location.LocationId] {
			seen[location.LocationId] = true
			specs = append(specs, &ProviderSpec{LocationId: &location.LocationId})
		}
	}
	return specs, nil
}

type uniqueExitCandidate struct {
	ProviderClientId        server.Id
	EgressKey               []byte
	LocationId              *server.Id
	CountryCode             string
	EstimatedBytesPerSecond int64
	Stable                  bool
	// the residential lock admits the provider: read for an unlocked draw
	// only, which takes such an exit last (drawUniqueExitCandidates)
	Residential bool
}

// drawUniqueExitCandidates returns up to want providers, in order of
// preference, whose egress key the network does not hold, each with a distinct
// key, and each of exitClass when one is given.
//
// An unlocked draw (no exitClass) takes the exits the residential lock admits
// last, so they stay for the residential-locked proxies, which can take no
// other (owner decision, 2026-12-13: "Prefer non-residential"). It draws on,
// up to CandidateDraws, until it has want other exits, since find-providers2
// ranks residential natives first, and it returns a residential exit only
// when fewer than want others qualify. A failed read of the lock leaves the
// batch's exits as drawn, unranked by class. A locked draw is unchanged.
//
// Then stable keys come first, then find-providers2's rank. The order holds
// on every return, a draw's error included: the caller uses what was drawn.
func drawUniqueExitCandidates(
	ctx context.Context,
	clientSession *session.ClientSession,
	networkId server.Id,
	specs []*ProviderSpec,
	excludeProviderIds []server.Id,
	exitClass string,
	settings *UniqueExitSettings,
	now time.Time,
	want int,
) ([]*uniqueExitCandidate, error) {
	// A place kept by an id whose row was merged away since is drawn as the row
	// it was merged into, by the table: the search follows its process's
	// location directory, which can be older than the merge or not loaded yet,
	// and a strict draw by the merged id then finds nothing. It is drawn by the
	// merged id as well: until the next score export after the merge, the
	// providers of the merged row are still listed under that id alone.
	drawSpecs := getKeptLocationSpecs(ctx, specs)
	for i, spec := range specs {
		if drawSpecs[i] != spec {
			drawSpecs = append(drawSpecs, spec)
		}
	}
	excluded := map[server.Id]bool{}
	excludeList := []server.Id{}
	exclude := func(clientId server.Id) {
		if !excluded[clientId] {
			excluded[clientId] = true
			excludeList = append(excludeList, clientId)
		}
	}
	for _, clientId := range excludeProviderIds {
		exclude(clientId)
	}
	// the network's own exits are excluded from the draw, so a draw is spent on
	// providers the network could actually take
	for _, clientId := range networkLiveExitProviderIds(ctx, networkId) {
		exclude(clientId)
	}

	source := getUniqueExitCandidateSource()
	candidates := []*uniqueExitCandidate{}
	// the candidates the draw prefers: all of a locked draw's, and an unlocked
	// draw's that are not residential
	preferredCount := 0
	seenKeys := map[string]bool{}
	var drawErr error
	for draw := 0; draw < settings.CandidateDraws && preferredCount < want; draw += 1 {
		providers, err := source(clientSession, drawSpecs, excludeList, settings.CandidateCount, exitClass)
		if err != nil {
			drawErr = err
			break
		}
		if len(providers) == 0 {
			break
		}
		fresh := []*FindProvidersProvider{}
		for _, provider := range providers {
			if excluded[provider.ClientId] {
				continue
			}
			exclude(provider.ClientId)
			fresh = append(fresh, provider)
		}
		if len(fresh) == 0 {
			break
		}
		batch := filterUniqueExitCandidates(ctx, networkId, fresh, exitClass, settings, now)
		if exitClass == "" && 0 < len(batch) {
			clientIds := make([]server.Id, 0, len(batch))
			for _, candidate := range batch {
				clientIds = append(clientIds, candidate.ProviderClientId)
			}
			if residential, err := ResidentialExitClientIds(ctx, clientIds, now); err == nil {
				for _, candidate := range batch {
					candidate.Residential = residential[candidate.ProviderClientId]
				}
			} else {
				glog.Infof("[upe]residential read for unlocked network %s: %s\n", networkId, err)
			}
		}
		for _, candidate := range batch {
			keyString := string(candidate.EgressKey)
			if seenKeys[keyString] {
				continue
			}
			seenKeys[keyString] = true
			candidates = append(candidates, candidate)
			if !candidate.Residential {
				preferredCount += 1
			}
		}
	}
	sort.SliceStable(candidates, func(i int, j int) bool {
		if candidates[i].Residential != candidates[j].Residential {
			return candidates[j].Residential
		}
		return candidates[i].Stable && !candidates[j].Stable
	})
	if want < len(candidates) {
		candidates = candidates[:want]
	}
	return candidates, drawErr
}

// The providers of a network's assignments that are not released. It reads
// proxy_exit_assignment_network_id_live, whose predicate is exactly these
// states (server db_proxy_unique_exit_schema.go).
const networkLiveExitProviderIdsSql = `
	SELECT provider_client_id
	FROM proxy_exit_assignment
	WHERE
		network_id = $1 AND
		state IN ('pending', 'active', 'replacing')
`

func networkLiveExitProviderIds(ctx context.Context, networkId server.Id) []server.Id {
	clientIds := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			networkLiveExitProviderIdsSql,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				server.Raise(result.Scan(&clientId))
				clientIds = append(clientIds, clientId)
			}
		})
	})
	return clientIds
}

// The slots each provider of $1 (uuid[]) has taken, by provider, leaving out
// the assignment $2 (the zero id for none). A provider's PinsPerProvider
// slots are taken by:
//   - an active (confirmed) pin;
//   - a pending pin assigned at or after $3 (uniqueExitPendingPinHeldSince);
//   - a device's own pending exit (client_unique_exit_model.go), which nothing
//     confirms, known by having no hosted device (no proxy_device_config row);
//   - a strict proxy's held (replacing) exit that its device had confirmed,
//     down (failing_since) at or after $4 (uniqueExitStrictHeldReservedSince):
//     another network's draw cannot take the slot, so the same address reopens
//     for the proxy (owner decision, 2026-12-13: "Reserve for 24 h").
//
// Any other held exit, and a released one, takes none. Each half is read by
// the provider index whose predicate its states repeat: pending and active
// pins by the live provider index, and held exits by the held provider index
// (server db_proxy_unique_exit_schema.go), whose few rows per provider are
// checked for their kind: the hosted device by its (client_id, instance_id)
// index, for pending pins past the hold only, and the proxy's mode by its
// primary key. The mode is a scalar subquery, which the planner never turns
// into a join, so the plan holds whatever the proxies' statistics say: as an
// EXISTS over a small proxy table, a generic plan read every proxy's mode to
// find the strict ones and their exits.
const proxyExitSlotCountsSql = `
	SELECT provider_client_id, count(*)
	FROM (
		SELECT provider_client_id
		FROM proxy_exit_assignment
		WHERE
			provider_client_id = ANY($1) AND
			assignment_id <> $2 AND
			state IN ('pending', 'active') AND (
				state = 'active' OR
				$3 <= assigned_at OR
				NOT EXISTS (
					SELECT 1
					FROM proxy_device_config
					WHERE proxy_device_config.client_id = proxy_exit_assignment.proxy_client_id
				)
			)
		UNION ALL
		SELECT provider_client_id
		FROM proxy_exit_assignment
		WHERE
			provider_client_id = ANY($1) AND
			assignment_id <> $2 AND
			state = 'replacing' AND
			confirmed_at IS NOT NULL AND
			$4 <= failing_since AND
			(
				SELECT proxy_unique_exit.replace_mode
				FROM proxy_unique_exit
				WHERE proxy_unique_exit.proxy_client_id = proxy_exit_assignment.proxy_client_id
			) = 'strict'
	) AS slots
	GROUP BY provider_client_id
`

// The oldest assigned_at at which a pending pin still holds its slot at now:
// PendingPinHold before now, or the zero time, before every pin, when the hold
// is not positive.
func uniqueExitPendingPinHeldSince(settings *UniqueExitSettings, now time.Time) time.Time {
	if settings.PendingPinHold <= 0 {
		return time.Time{}
	}
	return now.UTC().Add(-settings.PendingPinHold)
}

// The oldest failing_since at which a strict proxy's held confirmed exit still
// holds its slot at now: StrictHeldReserve before now. Nil when the reserve is
// not positive: compared with NULL, no held exit holds a slot.
func uniqueExitStrictHeldReservedSince(settings *UniqueExitSettings, now time.Time) *time.Time {
	if settings.StrictHeldReserve <= 0 {
		return nil
	}
	reservedSince := now.UTC().Add(-settings.StrictHeldReserve)
	return &reservedSince
}

// The slots each of providerClientIds has taken at now
// (proxyExitSlotCountsSql), leaving out the assignment exceptAssignmentId, the
// zero id for none. Providers without a pin are absent.
func proxyExitSlotPinCountsInConn(
	ctx context.Context,
	conn server.PgConn,
	providerClientIds []server.Id,
	exceptAssignmentId server.Id,
	settings *UniqueExitSettings,
	now time.Time,
) map[server.Id]int {
	pins := map[server.Id]int{}
	if len(providerClientIds) == 0 {
		return pins
	}
	result, err := conn.Query(
		ctx,
		proxyExitSlotCountsSql,
		providerClientIds,
		exceptAssignmentId,
		uniqueExitPendingPinHeldSince(settings, now),
		uniqueExitStrictHeldReservedSince(settings, now),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var clientId server.Id
			var count int
			server.Raise(result.Scan(&clientId, &count))
			pins[clientId] = count
		}
	})
	return pins
}

// The slots one provider has taken at now, leaving out the assignment
// exceptAssignmentId, as proxyExitSlotPinCountsInConn counts them, in a
// transaction.
func proxyExitSlotPinCountInTx(
	ctx context.Context,
	tx server.PgTx,
	providerClientId server.Id,
	exceptAssignmentId server.Id,
	settings *UniqueExitSettings,
	now time.Time,
) (count int) {
	result, err := tx.Query(
		ctx,
		proxyExitSlotCountsSql,
		[]server.Id{providerClientId},
		exceptAssignmentId,
		uniqueExitPendingPinHeldSince(settings, now),
		uniqueExitStrictHeldReservedSince(settings, now),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var clientId server.Id
			server.Raise(result.Scan(&clientId, &count))
		}
	})
	return
}

type providerEgressKeyRow struct {
	key []byte
	// the same probe's key under a cutover's second secret, nil without one
	altKey      []byte
	stableCount int
	locationId  *server.Id
	countryCode string
}

// filterUniqueExitCandidates keeps, in the given order, the providers with a
// fresh key the network does not hold, with a free slot under the pin cap
// (proxyExitSlotCountsSql), either stable or not slot-like, and admitted by the
// residential lock when exitClass asks for it. A provider that its pings dropped,
// or whose real country (provider_real_country.go) is another one than its
// address's, is left out: a unique exit is its address, and shows the address's
// country. A proxy that has one keeps it.
// The lock is read here whatever the source answered, so a source that
// returns a hosting exit can never pin a residential-locked proxy to it; a
// failed read admits no provider.
func filterUniqueExitCandidates(
	ctx context.Context,
	networkId server.Id,
	providers []*FindProvidersProvider,
	exitClass string,
	settings *UniqueExitSettings,
	now time.Time,
) []*uniqueExitCandidate {
	clientIds := make([]server.Id, 0, len(providers))
	for _, provider := range providers {
		clientIds = append(clientIds, provider.ClientId)
	}

	var admitted map[server.Id]bool
	if exitClass != "" {
		var err error
		admitted, err = ResidentialExitClientIds(ctx, clientIds, now)
		if err != nil {
			glog.Infof("[upe]residential read for network %s: %s\n", networkId, err)
			return nil
		}
		admittedClientIds := make([]server.Id, 0, len(admitted))
		for _, clientId := range clientIds {
			if admitted[clientId] {
				admittedClientIds = append(admittedClientIds, clientId)
			}
		}
		if len(admittedClientIds) == 0 {
			return nil
		}
		clientIds = admittedClientIds
	}

	keyRows := map[server.Id]*providerEgressKeyRow{}
	held := map[string]bool{}
	pins := map[server.Id]int{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					egress.client_id,
					egress.egress_key,
					egress.egress_key_alt,
					egress.egress_key_stable_count,
					egress.location_id,
					egress.country_code
				FROM provider_egress_location AS egress
				LEFT JOIN network_client_location_reliability AS rollup ON
					rollup.client_id = egress.client_id
				LEFT JOIN location AS rollup_country ON
					rollup_country.location_id = rollup.country_location_id
				WHERE
					egress.client_id = ANY($1) AND
					egress.egress_key IS NOT NULL AND
					$2 <= egress.egress_key_observed_at AND
					`+exitShowsListedCountrySql("rollup", "rollup_country", "egress.country_code")+` AND
					NOT `+providerCountryDroppedSql("egress.client_id", "$3")+`
			`,
			clientIds,
			now.UTC().Add(-settings.EgressKeyMaxAge),
			now.UTC(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				row := &providerEgressKeyRow{}
				var locationId server.Id
				server.Raise(result.Scan(&clientId, &row.key, &row.altKey, &row.stableCount, &locationId, &row.countryCode))
				row.locationId = &locationId
				keyRows[clientId] = row
			}
		})

		// a cutover's other key of a probe is the same address: the network
		// holds it under either
		keys := [][]byte{}
		for _, row := range keyRows {
			keys = append(keys, row.key)
			if row.altKey != nil {
				keys = append(keys, row.altKey)
			}
		}
		if 0 < len(keys) {
			result, err = conn.Query(
				ctx,
				`
					SELECT egress_key
					FROM proxy_exit_assignment
					WHERE
						network_id = $1 AND
						state IN ('pending', 'active') AND
						egress_key = ANY($2)
				`,
				networkId,
				keys,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var key []byte
					server.Raise(result.Scan(&key))
					held[string(key)] = true
				}
			})
		}

		pins = proxyExitSlotPinCountsInConn(ctx, conn, clientIds, server.Id{}, settings, now)
	})

	unstable := []server.Id{}
	for clientId, row := range keyRows {
		if row.stableCount < settings.StableProbeCount {
			unstable = append(unstable, clientId)
		}
	}
	slotLike := uniqueExitSlotLike(ctx, unstable, settings)

	candidates := []*uniqueExitCandidate{}
	for _, provider := range providers {
		if admitted != nil && !admitted[provider.ClientId] {
			continue
		}
		row, ok := keyRows[provider.ClientId]
		if !ok {
			continue
		}
		if held[string(row.key)] || (row.altKey != nil && held[string(row.altKey)]) {
			continue
		}
		if settings.PinsPerProvider <= pins[provider.ClientId] {
			continue
		}
		stable := settings.StableProbeCount <= row.stableCount
		if !stable && slotLike[provider.ClientId] {
			continue
		}
		var estimate int64
		if provider.HasEstimatedBytesPerSecond {
			estimate = int64(provider.EstimatedBytesPerSecond)
		}
		candidates = append(candidates, &uniqueExitCandidate{
			ProviderClientId:        provider.ClientId,
			EgressKey:               row.key,
			LocationId:              row.locationId,
			CountryCode:             row.countryCode,
			EstimatedBytesPerSecond: estimate,
			Stable:                  stable,
		})
	}
	return candidates
}

// the slot-like check, injectable for tests
var uniqueExitSlotLike = uniqueExitSlotLikeProviders

func Testing_SetUniqueExitSlotLike(slotLike func(ctx context.Context, clientIds []server.Id, settings *UniqueExitSettings) map[server.Id]bool) func() {
	previous := uniqueExitSlotLike
	uniqueExitSlotLike = slotLike
	return func() {
		uniqueExitSlotLike = previous
	}
}

// uniqueExitSlotLikeProviders is the set of providers whose connected address
// carries at least SharedAddressSlotThreshold connected clients. The proxy
// miner gives each SOCKS5 exit its own provider slot on one address, and such
// an exit may egress through a rotating upstream. Each address is counted to
// the threshold and no further, so a host with tens of thousands of slots
// costs no more than one with ten.
func uniqueExitSlotLikeProviders(ctx context.Context, clientIds []server.Id, settings *UniqueExitSettings) map[server.Id]bool {
	slotLike := map[server.Id]bool{}
	if len(clientIds) == 0 || settings.SharedAddressSlotThreshold <= 0 {
		return slotLike
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					c.client_id,
					(
						SELECT count(*)
						FROM (
							SELECT 1
							FROM network_client_connection s
							WHERE
								s.client_address_hash = c.client_address_hash AND
								s.connected = true
							LIMIT $2
						) bounded
					)
				FROM network_client_connection c
				WHERE
					c.client_id = ANY($1) AND
					c.connected = true
			`,
			clientIds,
			settings.SharedAddressSlotThreshold,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				var count int
				server.Raise(result.Scan(&clientId, &count))
				if settings.SharedAddressSlotThreshold <= count {
					slotLike[clientId] = true
				}
			}
		})
	})
	return slotLike
}

// Assignments

type proxyExitAssignment struct {
	AssignmentId            server.Id
	NetworkId               server.Id
	ProxyClientId           server.Id
	ProviderClientId        server.Id
	EgressKey               []byte
	State                   string
	LocationId              *server.Id
	CountryCode             string
	EstimatedBytesPerSecond int64
	AssignedAt              time.Time
	ConfirmedAt             *time.Time
	FailingSince            *time.Time
	FailingReason           string
}

const proxyExitAssignmentColumns = `
	assignment_id,
	network_id,
	proxy_client_id,
	provider_client_id,
	egress_key,
	state,
	location_id,
	country_code,
	estimated_bytes_per_second,
	assigned_at,
	confirmed_at,
	failing_since,
	failing_reason
`

func scanProxyExitAssignment(scan func(dest ...any) error) *proxyExitAssignment {
	a := &proxyExitAssignment{}
	server.Raise(scan(
		&a.AssignmentId,
		&a.NetworkId,
		&a.ProxyClientId,
		&a.ProviderClientId,
		&a.EgressKey,
		&a.State,
		&a.LocationId,
		&a.CountryCode,
		&a.EstimatedBytesPerSecond,
		&a.AssignedAt,
		&a.ConfirmedAt,
		&a.FailingSince,
		&a.FailingReason,
	))
	return a
}

// tryLockUniqueExitKeyInTx takes the lock every writer of the network's key
// takes, or reports that another transaction holds it.
func tryLockUniqueExitKeyInTx(ctx context.Context, tx server.PgTx, networkId server.Id, key []byte) (locked bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`,
		fmt.Sprintf("proxy-unique-exit-key:%s:%x", networkId, key),
	).Scan(&locked))
	return
}

// A provider's pin count is decided under its lock. The lock is tried, never
// waited for: two allocations for different networks may want the same
// providers in different orders, and waiting could deadlock them. A provider
// another allocation holds is simply skipped.
func tryLockUniqueExitProviderInTx(ctx context.Context, tx server.PgTx, providerClientId server.Id) (locked bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`,
		"proxy-unique-exit-provider:"+providerClientId.String(),
	).Scan(&locked))
	return
}

// insertProxyExitAssignmentInTx pins proxyClientId to the first candidate it
// can take. A candidate is lost to the pin cap (its provider has no free
// slot, proxyExitSlotCountsSql), or to a concurrent allocation of its key, which
// the unique index refuses (ON CONFLICT DO NOTHING).
func insertProxyExitAssignmentInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	proxyClientId server.Id,
	candidates []*uniqueExitCandidate,
	settings *UniqueExitSettings,
	now time.Time,
) *proxyExitAssignment {
	for _, candidate := range candidates {
		if !tryLockUniqueExitProviderInTx(ctx, tx, candidate.ProviderClientId) ||
			!tryLockUniqueExitKeyInTx(ctx, tx, networkId, candidate.EgressKey) {
			proxyUniqueExitAllocations.WithLabelValues("collision_retry", "").Inc()
			continue
		}
		if settings.PinsPerProvider <= proxyExitSlotPinCountInTx(ctx, tx, candidate.ProviderClientId, server.Id{}, settings, now) {
			continue
		}
		assignment := &proxyExitAssignment{
			AssignmentId:            server.NewId(),
			NetworkId:               networkId,
			ProxyClientId:           proxyClientId,
			ProviderClientId:        candidate.ProviderClientId,
			EgressKey:               candidate.EgressKey,
			State:                   proxyExitAssignmentPending,
			LocationId:              candidate.LocationId,
			CountryCode:             candidate.CountryCode,
			EstimatedBytesPerSecond: candidate.EstimatedBytesPerSecond,
			AssignedAt:              now.UTC(),
		}
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO proxy_exit_assignment (
					assignment_id,
					network_id,
					proxy_client_id,
					provider_client_id,
					egress_key,
					state,
					location_id,
					country_code,
					estimated_bytes_per_second,
					assigned_at
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
				ON CONFLICT DO NOTHING
			`,
			assignment.AssignmentId,
			assignment.NetworkId,
			assignment.ProxyClientId,
			assignment.ProviderClientId,
			assignment.EgressKey,
			assignment.State,
			assignment.LocationId,
			assignment.CountryCode,
			assignment.EstimatedBytesPerSecond,
			assignment.AssignedAt,
		))
		if tag.RowsAffected() == 1 {
			proxyUniqueExitAllocations.WithLabelValues("assigned", "").Inc()
			return assignment
		}
		proxyUniqueExitAllocations.WithLabelValues("collision_retry", "").Inc()
	}
	return nil
}

// UniqueExitPinnedLocation is the device location of a pinned proxy: the one
// provider, which the sdk makes a fixed window of one client
// (sdk/device_local.go, FixedDestinationSize).
func UniqueExitPinnedLocation(providerClientId server.Id, countryCode string) *sdk.ConnectLocation {
	return &sdk.ConnectLocation{
		ConnectLocationId: &sdk.ConnectLocationId{
			ClientId: sdk.RequireIdFromBytes(providerClientId.Bytes()),
		},
		CountryCode: countryCode,
	}
}

type proxyUniqueExitConfig struct {
	ProxyClientId server.Id
	NetworkId     server.Id
	ReplaceMode   string
	Specs         []*ProviderSpec
	// a device's row that kept its caller's country, rewritten to best
	// available placed by its exit's country until the device's next set by
	// the first version of ReplaceKeptExitCountries, which marks none now:
	// its specs are read as that country while the device asks
	// (clientExitKeptSpecs)
	SpecsInExitCountry bool
	// the class every exit of the proxy must have, empty for any
	ExitClass   string
	State       string
	StateReason string
	// the last state change: a hold's time
	UpdateTime time.Time
}

func insertProxyUniqueExitInTx(
	ctx context.Context,
	tx server.PgTx,
	proxyClientId server.Id,
	networkId server.Id,
	replaceMode string,
	specs []*ProviderSpec,
	exitClass string,
	now time.Time,
) {
	specsJson, err := json.Marshal(specs)
	server.Raise(err)
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO proxy_unique_exit (
				proxy_client_id,
				network_id,
				replace_mode,
				specs_json,
				exit_class,
				state,
				create_time,
				update_time
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $7)
			ON CONFLICT (proxy_client_id) DO UPDATE SET
				replace_mode = EXCLUDED.replace_mode,
				specs_json = EXCLUDED.specs_json,
				specs_in_exit_country = false,
				exit_class = EXCLUDED.exit_class,
				state = EXCLUDED.state,
				state_reason = '',
				update_time = EXCLUDED.update_time
		`,
		proxyClientId,
		networkId,
		replaceMode,
		string(specsJson),
		exitClass,
		ProxyExitStateAssigned,
		now.UTC(),
	))
}

func loadProxyUniqueExitConfigs(ctx context.Context, proxyClientIds []server.Id) map[server.Id]*proxyUniqueExitConfig {
	configs := map[server.Id]*proxyUniqueExitConfig{}
	if len(proxyClientIds) == 0 {
		return configs
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					proxy_client_id,
					network_id,
					replace_mode,
					specs_json,
					specs_in_exit_country,
					exit_class,
					state,
					state_reason,
					update_time
				FROM proxy_unique_exit
				WHERE proxy_client_id = ANY($1)
			`,
			proxyClientIds,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				config := &proxyUniqueExitConfig{}
				var specsJson string
				server.Raise(result.Scan(
					&config.ProxyClientId,
					&config.NetworkId,
					&config.ReplaceMode,
					&specsJson,
					&config.SpecsInExitCountry,
					&config.ExitClass,
					&config.State,
					&config.StateReason,
					&config.UpdateTime,
				))
				if err := json.Unmarshal([]byte(specsJson), &config.Specs); err != nil {
					glog.Errorf("[upe]unreadable specs for proxy %s: %s\n", config.ProxyClientId, err)
					config.Specs = []*ProviderSpec{{BestAvailable: true}}
				}
				configs[config.ProxyClientId] = config
			}
		})
	})
	return configs
}

func setProxyUniqueExitStateInTx(ctx context.Context, tx server.PgTx, proxyClientId server.Id, state string, reason string, now time.Time) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE proxy_unique_exit
			SET state = $2, state_reason = $3, update_time = $4
			WHERE proxy_client_id = $1
		`,
		proxyClientId,
		state,
		reason,
		now.UTC(),
	))
}

// uniqueExitProxyActive reports whether the proxy's client is active in the
// network. remove-client only deactivates the client: the proxy_unique_exit
// row and the exit stay until the sweeper releases them.
func uniqueExitProxyActive(ctx context.Context, proxyClientId server.Id, networkId server.Id) (active bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1
					FROM network_client
					WHERE
						client_id = $1 AND
						network_id = $2 AND
						active = true
				)
			`,
			proxyClientId,
			networkId,
		).Scan(&active))
	})
	return
}

// lockActiveUniqueExitProxyInTx share-locks the proxy's client row while the
// client is active, and reports whether it is. The lock conflicts with every
// write of the row, so a removal either commits before it, and the client
// reads removed, or waits for this transaction. A move takes it before the
// assignment's lock. The other writers of a live assignment (confirm, hold,
// key update, the sweeper's release) lock no client row, and a create writes
// only its new proxy's rows, so the order cannot deadlock.
func lockActiveUniqueExitProxyInTx(ctx context.Context, tx server.PgTx, proxyClientId server.Id, networkId server.Id) (active bool) {
	result, err := tx.Query(
		ctx,
		`
			SELECT client_id
			FROM network_client
			WHERE
				client_id = $1 AND
				network_id = $2 AND
				active = true
			FOR SHARE
		`,
		proxyClientId,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		active = result.Next()
	})
	return
}

func loadLiveProxyExitAssignmentInTx(ctx context.Context, tx server.PgTx, proxyClientId server.Id) *proxyExitAssignment {
	var assignment *proxyExitAssignment
	result, err := tx.Query(
		ctx,
		`
			SELECT `+proxyExitAssignmentColumns+`
			FROM proxy_exit_assignment
			WHERE
				proxy_client_id = $1 AND
				state IN ('pending', 'active', 'replacing')
			FOR UPDATE
		`,
		proxyClientId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			assignment = scanProxyExitAssignment(result.Scan)
		}
	})
	return assignment
}

func loadLiveProxyExitAssignment(ctx context.Context, proxyClientId server.Id) *proxyExitAssignment {
	var assignment *proxyExitAssignment
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT `+proxyExitAssignmentColumns+`
				FROM proxy_exit_assignment
				WHERE
					proxy_client_id = $1 AND
					state IN ('pending', 'active', 'replacing')
			`,
			proxyClientId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				assignment = scanProxyExitAssignment(result.Scan)
			}
		})
	})
	return assignment
}

// releaseProxyExitAssignmentInTx releases the assignment and reports whether
// this call did; the caller observes the lifetime once the release commits.
func releaseProxyExitAssignmentInTx(ctx context.Context, tx server.PgTx, assignment *proxyExitAssignment, reason string, now time.Time) (released bool) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE proxy_exit_assignment
			SET
				state = 'released',
				released_at = $2,
				release_reason = $3
			WHERE
				assignment_id = $1 AND
				state <> 'released'
		`,
		assignment.AssignmentId,
		now.UTC(),
		reason,
	))
	return tag.RowsAffected() == 1
}

func observeProxyExitLifetime(assignment *proxyExitAssignment, now time.Time) {
	proxyUniqueExitAssignmentLifetime.Observe(max(0, now.Sub(assignment.AssignedAt).Seconds()))
}

// setProxyDeviceConfigLocationInTx repins a proxy's stored device config, so a
// device created from it starts on the new exit. The redis mirror is written
// after the commit with the json returned here.
func setProxyDeviceConfigLocationInTx(
	ctx context.Context,
	tx server.PgTx,
	proxyClientId server.Id,
	location *sdk.ConnectLocation,
) (proxyIds []server.Id, configJsons [][]byte) {
	type row struct {
		proxyId    server.Id
		configJson string
	}
	rows := []row{}
	result, err := tx.Query(
		ctx,
		`
			SELECT proxy_id, config_json
			FROM proxy_device_config
			WHERE client_id = $1
			FOR UPDATE
		`,
		proxyClientId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var r row
			server.Raise(result.Scan(&r.proxyId, &r.configJson))
			rows = append(rows, r)
		}
	})
	for _, r := range rows {
		config := &ProxyDeviceConfig{}
		if err := json.Unmarshal([]byte(r.configJson), config); err != nil {
			glog.Errorf("[upe]unreadable device config for proxy %s: %s\n", r.proxyId, err)
			continue
		}
		if config.InitialDeviceState == nil {
			config.InitialDeviceState = &ProxyDeviceState{}
		}
		config.InitialDeviceState.Location = location
		configJson, err := json.Marshal(config)
		server.Raise(err)
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE proxy_device_config SET config_json = $2 WHERE proxy_id = $1`,
			r.proxyId,
			string(configJson),
		))
		proxyIds = append(proxyIds, r.proxyId)
		configJsons = append(configJsons, configJson)
	}
	return
}

// The device's view

// ProxyExitForDevice is what a unique-exit proxy device needs to stay pinned:
// the provider, and its estimate for the throughput share. A strict device
// also reads whether the exit is failing, to close its gate at once.
type ProxyExitForDevice struct {
	AssignmentId            server.Id
	ProviderClientId        server.Id
	CountryCode             string
	State                   string
	EstimatedBytesPerSecond int64
	// why the exit is failing (offline, unreachable, collision, ip_changed,
	// ...), empty while it is not
	FailingReason string
	// the proxy's replace mode: auto, manual or strict
	ReplaceMode string
	// an idle auto proxy's failed exit, held with no pin until the proxy is
	// used again: the device, which asks for its exit as it loads, has it
	// moved (AllocateParkedProxyExit)
	Parked bool
}

func GetProxyExitForDevice(ctx context.Context, proxyClientId server.Id) *ProxyExitForDevice {
	var exit *ProxyExitForDevice
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					assignment.assignment_id,
					assignment.provider_client_id,
					assignment.country_code,
					assignment.state,
					assignment.estimated_bytes_per_second,
					assignment.failing_reason,
					COALESCE(config.replace_mode, ''),
					assignment.state = 'replacing' AND COALESCE(config.state, '') = $2
				FROM proxy_exit_assignment AS assignment
				LEFT JOIN proxy_unique_exit AS config ON
					config.proxy_client_id = assignment.proxy_client_id
				WHERE
					assignment.proxy_client_id = $1 AND
					assignment.state IN ('pending', 'active', 'replacing')
			`,
			proxyClientId,
			proxyUniqueExitStateParked,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				exit = &ProxyExitForDevice{}
				server.Raise(result.Scan(
					&exit.AssignmentId,
					&exit.ProviderClientId,
					&exit.CountryCode,
					&exit.State,
					&exit.EstimatedBytesPerSecond,
					&exit.FailingReason,
					&exit.ReplaceMode,
					&exit.Parked,
				))
			}
		})
	})
	return exit
}

// AllocateParkedProxyExit gives a parked proxy a new exit when its device asks
// for one, which a device does as it loads: the proxy is in use again. The
// draw is the sweep's, under a session of the proxy's network without an
// address, and skips the replacement caps (proxyExitMoveUnpark). Without
// supply the proxy is held for supply and the held lane retries it while it is
// in use. It returns the device's view after: the new exit, the held one, or
// nil once the proxy has no live exit. A proxy that is not parked, or that
// another writer moved meanwhile, is answered as it is, and draws nothing.
func AllocateParkedProxyExit(ctx context.Context, proxyClientId server.Id, now time.Time) *ProxyExitForDevice {
	config := loadProxyUniqueExitConfigs(ctx, []server.Id{proxyClientId})[proxyClientId]
	if config != nil && config.State == proxyUniqueExitStateParked && config.ReplaceMode == UniqueExitReplaceAuto {
		if current := loadLiveProxyExitAssignment(ctx, proxyClientId); current != nil && current.State == proxyExitAssignmentReplacing {
			networkSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", &session.ByJwt{NetworkId: config.NetworkId})
			defer networkSession.Cancel()
			replaceProxyExit(ctx, networkSession, config, current, ProxyExitReasonParked, proxyExitMoveUnpark, GetUniqueExitSettings(), now)
		}
	}
	return GetProxyExitForDevice(ctx, proxyClientId)
}

const (
	ProxyExitConfirmMatch            = "match"
	ProxyExitConfirmChangedUnique    = "changed_unique"
	ProxyExitConfirmChangedCollision = "changed_collision"
	ProxyExitConfirmStale            = "stale"
	// a strict proxy's exit answered from a new address: the assignment keeps
	// its pinned key and is marked failing ip_changed, for the sweeper to hold
	ProxyExitConfirmChangedHeld = "changed_held"
	// a pending pin past UniqueExitSettings.PendingPinHold, which held no
	// slot, was confirmed only once its provider was full: the exit is marked
	// failing cap, for the sweeper to move (auto) or hold (manual, strict)
	ProxyExitConfirmFull = "full"
)

// What a confirm that would activate an exit decided about its provider's
// slots (claimProxyExitPinSlotInTx).
type proxyExitPinSlotClaim int

const (
	// the pin holds a slot: it is active, pending within its hold, or took a
	// free slot now
	proxyExitPinSlotHeld proxyExitPinSlotClaim = iota
	// another writer holds the provider's lock: the next confirm decides
	proxyExitPinSlotBusy
	// the provider filled while the pin held no slot: the exit is lost
	proxyExitPinSlotFull
)

// claimProxyExitPinSlotInTx decides, for a confirm about to activate
// assignment, whether the pin holds one of its provider's slots. An active
// pin, and a pending pin within PendingPinHold, hold one already. A pending
// pin past the hold holds none (proxyExitSlotCountsSql), so its first confirm
// takes one now if the provider has one free, under the provider's lock, which
// every pin takes: an allocation cannot fill the slot between the count and
// the activation. The lock is tried, never waited for.
func claimProxyExitPinSlotInTx(
	ctx context.Context,
	tx server.PgTx,
	assignment *proxyExitAssignment,
	settings *UniqueExitSettings,
	now time.Time,
) proxyExitPinSlotClaim {
	if assignment.State != proxyExitAssignmentPending || !assignment.AssignedAt.Before(uniqueExitPendingPinHeldSince(settings, now)) {
		return proxyExitPinSlotHeld
	}
	if !tryLockUniqueExitProviderInTx(ctx, tx, assignment.ProviderClientId) {
		return proxyExitPinSlotBusy
	}
	if settings.PinsPerProvider <= proxyExitSlotPinCountInTx(ctx, tx, assignment.ProviderClientId, assignment.AssignmentId, settings, now) {
		return proxyExitPinSlotFull
	}
	return proxyExitPinSlotHeld
}

// Marks an exit whose pin lost its slot failing cap, for the sweeper to move
// or hold at once (SweepProxyExits).
func markProxyExitPinSlotLostInTx(ctx context.Context, tx server.PgTx, assignmentId server.Id, now time.Time) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE proxy_exit_assignment
			SET
				failing_since = COALESCE(failing_since, $2),
				failing_reason = $3
			WHERE assignment_id = $1
		`,
		assignmentId,
		now.UTC(),
		ProxyExitReasonCap,
	))
}

// ConfirmProxyExit records what the device saw through its own tunnel. The
// same key activates the assignment. A new key the network does not hold
// replaces the stored one (a residential IP moved). A new key another of the
// network's exits holds is a collision, which the sweeper replaces without a
// grace. An assignment that is no longer the proxy's is stale and changes
// nothing.
//
// A strict proxy (HOSTED-PROXY-RESIDENTIAL-LOCK.md) never takes a new key: a
// new address marks the exit failing ip_changed, which the sweeper holds,
// and a held strict exit whose pinned address answers again is reactivated,
// unless the sweeper would hold it again (heldProxyExitFailure).
// A residential-locked proxy in another mode cannot take one either, since
// only a probed address was classified: the new address marks the exit
// failing exit_class, which the sweeper replaces (auto) or holds (manual).
//
// An auto proxy's held exit that answers its device again is reactivated the
// same way: the proxy goes back to the exit it still runs on, instead of
// waiting for another one. An unlocked one may answer from a new address the
// network does not hold, as an active one may. A manual proxy's hold ends only
// with a rotate.
func ConfirmProxyExit(
	ctx context.Context,
	proxyClientId server.Id,
	assignmentId server.Id,
	observedKey []byte,
	now time.Time,
) (outcome string) {
	return ConfirmProxyExitKeys(ctx, proxyClientId, assignmentId, [][]byte{observedKey}, now)
}

// ConfirmProxyExitKeys is ConfirmProxyExit with the address the device saw
// keyed under every listed secret (UniqueExitEgressKeys), the primary first.
// A stored key equal to any of them is the same address: during a key
// cutover (provider sweep Q5) an exit stored under the other secret
// matches, and moves to the primary key when the network does not hold it.
// A new address is judged, and stored, by its primary key.
func ConfirmProxyExitKeys(
	ctx context.Context,
	proxyClientId server.Id,
	assignmentId server.Id,
	observedKeys [][]byte,
	now time.Time,
) (outcome string) {
	observedKey := observedKeys[0]
	settings := GetUniqueExitSettings()
	outcome = ProxyExitConfirmStale
	// the held exit that answered, its lock, and what its return is reported as
	var held *proxyExitAssignment
	var heldExitClass string
	var heldOutcome string
	server.Tx(ctx, func(tx server.PgTx) {
		held, heldExitClass, heldOutcome = nil, "", ""
		assignment := loadLiveProxyExitAssignmentInTx(ctx, tx, proxyClientId)
		if assignment == nil || assignment.AssignmentId != assignmentId {
			outcome = ProxyExitConfirmStale
			return
		}
		replaceMode, exitClass := loadProxyUniqueExitModeInTx(ctx, tx, proxyClientId)
		matched := uniqueExitKeyIndex(observedKeys, assignment.EgressKey)
		if assignment.State == proxyExitAssignmentReplacing {
			switch {
			case 0 <= matched && (replaceMode == UniqueExitReplaceStrict || replaceMode == UniqueExitReplaceAuto):
				held, heldExitClass, heldOutcome = assignment, exitClass, ProxyExitConfirmMatch
			case matched < 0 && replaceMode == UniqueExitReplaceAuto && exitClass == "":
				held, heldOutcome = assignment, ProxyExitConfirmChangedUnique
			}
			outcome = ProxyExitConfirmStale
			return
		}
		// a pin activated here must hold one of its provider's slots
		claimSlot := func() bool {
			switch claimProxyExitPinSlotInTx(ctx, tx, assignment, settings, now) {
			case proxyExitPinSlotBusy:
				outcome = ProxyExitConfirmStale
				return false
			case proxyExitPinSlotFull:
				markProxyExitPinSlotLostInTx(ctx, tx, assignmentId, now)
				outcome = ProxyExitConfirmFull
				return false
			}
			return true
		}
		if 0 <= matched {
			if !claimSlot() {
				return
			}
			// the same address. One stored under a cutover's other secret
			// moves to the primary key, which the network may not hold under
			// another exit; a busy or held key leaves it for a later confirm
			key := assignment.EgressKey
			if 0 < matched &&
				tryLockUniqueExitKeyInTx(ctx, tx, assignment.NetworkId, observedKey) &&
				!proxyExitKeyTakenInTx(ctx, tx, assignment.NetworkId, observedKey, assignmentId) {
				key = observedKey
			}
			// the failures this confirm answers: it reached the exit, which
			// answered from its pinned address, and its pin holds a slot
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE proxy_exit_assignment
					SET
						state = 'active',
						confirmed_at = $2,
						egress_key = $3,
						failing_since = CASE WHEN failing_reason IN ('unreachable', 'offline', 'ip_changed', 'cap') THEN NULL ELSE failing_since END,
						failing_reason = CASE WHEN failing_reason IN ('unreachable', 'offline', 'ip_changed', 'cap') THEN '' ELSE failing_reason END
					WHERE assignment_id = $1
				`,
				assignmentId,
				now.UTC(),
				key,
			))
			outcome = ProxyExitConfirmMatch
			return
		}
		if replaceMode == UniqueExitReplaceStrict || exitClass != "" {
			reason := ProxyExitReasonExitClass
			if replaceMode == UniqueExitReplaceStrict {
				reason = ProxyExitReasonIpChanged
			}
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE proxy_exit_assignment
					SET
						failing_since = COALESCE(failing_since, $2),
						failing_reason = $3
					WHERE assignment_id = $1
				`,
				assignmentId,
				now.UTC(),
				reason,
			))
			outcome = ProxyExitConfirmChangedHeld
			return
		}
		if !tryLockUniqueExitKeyInTx(ctx, tx, assignment.NetworkId, observedKey) {
			// another writer holds the new key right now: decide on the next
			// confirm
			outcome = ProxyExitConfirmStale
			return
		}
		var taken bool
		server.Raise(tx.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1
					FROM proxy_exit_assignment
					WHERE
						network_id = $1 AND
						egress_key = $2 AND
						state IN ('pending', 'active') AND
						assignment_id <> $3
				)
			`,
			assignment.NetworkId,
			observedKey,
			assignmentId,
		).Scan(&taken))
		if taken {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE proxy_exit_assignment
					SET
						failing_since = COALESCE(failing_since, $2),
						failing_reason = 'collision'
					WHERE assignment_id = $1
				`,
				assignmentId,
				now.UTC(),
			))
			outcome = ProxyExitConfirmChangedCollision
			return
		}
		if !claimSlot() {
			return
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE proxy_exit_assignment
				SET
					egress_key = $2,
					state = 'active',
					confirmed_at = $3,
					failing_since = NULL,
					failing_reason = ''
				WHERE assignment_id = $1
			`,
			assignmentId,
			observedKey,
			now.UTC(),
		))
		outcome = ProxyExitConfirmChangedUnique
	})
	if held != nil && reactivateHeldProxyExit(ctx, held, heldExitClass, observedKeys, true, now) {
		outcome = heldOutcome
	}
	proxyUniqueExitConfirms.WithLabelValues(outcome).Inc()
	return
}

// loadProxyUniqueExitModeInTx reads a unique-exit proxy's replace mode and
// exit class, both empty for a proxy without a row.
func loadProxyUniqueExitModeInTx(ctx context.Context, tx server.PgTx, proxyClientId server.Id) (replaceMode string, exitClass string) {
	result, err := tx.Query(
		ctx,
		`
			SELECT replace_mode, exit_class
			FROM proxy_unique_exit
			WHERE proxy_client_id = $1
		`,
		proxyClientId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&replaceMode, &exitClass))
		}
	})
	return
}

// heldProxyExitFailure is the failure the sweeper would hold or replace an
// exit for now, by what it reads about the exit's provider: a bad verdict, an
// exit that is no longer residential (for a locked proxy), or a provider that
// is offline. Empty is none.
//
// A confirm that just saw the exit's address answers the sweeper's other
// reasons itself, through the proxy's own tunnel: that a strict proxy's
// address is the pinned one (ip_changed), and that the device reaches the exit
// (unreachable). A return without a confirm is never made for an unreachable
// exit (proxyExitProbe.returns).
//
// The reads are the sweeper's own, so the two agree: an exit this passes is not
// held again at the next pass. A read that fails is an error, and says nothing
// about the exit: the sweeper decides nothing on it, and a held exit stays
// held.
func heldProxyExitFailure(ctx context.Context, providerClientId server.Id, exitClass string, now time.Time) (reason string, returnErr error) {
	providerIds := []server.Id{providerClientId}
	excluded, err := uniqueExitProviderExcluded(ctx, providerIds)
	if err != nil {
		return "", err
	}
	if excluded[providerClientId] {
		return ProxyExitReasonVerdict, nil
	}
	if exitClass != "" {
		residential, err := ResidentialExitClientIds(ctx, providerIds, now)
		if err != nil {
			return "", err
		}
		if !residential[providerClientId] {
			return ProxyExitReasonExitClass, nil
		}
	}
	offline, err := uniqueExitProviderOffline(ctx, providerIds, now)
	if err != nil {
		return "", err
	}
	if offline[providerClientId] {
		return ProxyExitReasonOffline, nil
	}
	return "", nil
}

// reactivateHeldProxyExit gives a held exit back to its proxy, and reports
// whether it did: the proxy never left it, so its device moves nowhere and its
// exit id stays. keys are the address the exit answers from now, keyed under
// each secret (UniqueExitEgressKeys), the primary first. confirmed is whether
// the proxy's own device saw it answer; otherwise a probe did
// (proxyExitProbe). The sweeper must have no reason to hold it
// (heldProxyExitFailure), the address must be free in the network, and its
// provider under its pin cap. What it is held for is read first, without a
// connection or the assignment's row held. A hold that changed meanwhile is
// not reopened on what was read: the next confirm, or the held lane's next
// run, reads again.
func reactivateHeldProxyExit(ctx context.Context, held *proxyExitAssignment, exitClass string, keys [][]byte, confirmed bool, now time.Time) (reactivated bool) {
	reason, err := heldProxyExitFailure(ctx, held.ProviderClientId, exitClass, now)
	if err != nil {
		glog.Infof("[upe]held exit of proxy %s: %s\n", held.ProxyClientId, err)
		return false
	}
	if reason != "" {
		return false
	}
	server.Tx(ctx, func(tx server.PgTx) {
		reactivated = false
		live := loadLiveProxyExitAssignmentInTx(ctx, tx, held.ProxyClientId)
		if live == nil ||
			live.AssignmentId != held.AssignmentId ||
			live.State != held.State ||
			live.FailingReason != held.FailingReason {
			// moved, reopened or held for another reason since
			return
		}
		reactivated = reactivateHeldProxyExitInTx(ctx, tx, live, keys, confirmed, now)
	}, server.TxReadCommitted)
	if reactivated {
		proxyUniqueExitAllocations.WithLabelValues("returned", "").Inc()
	}
	return
}

// reactivateHeldProxyExitInTx makes a held exit live again on the address of
// keys. No two live exits of a network share an address, so the address must
// be free under every key, and its lock is taken first, which every other
// writer of the address takes too: of a return and another proxy's allocation
// of the address, one is made. The provider must have a free slot under its
// pin cap (proxyExitSlotCountsSql). The count leaves the exit itself out: a
// strict proxy's confirmed exit held for under StrictHeldReserve keeps its own
// slot, so other networks' pins cannot fill the provider meanwhile. The
// writers' locks are tried, never waited for; a busy one leaves the exit held
// for the next try. The transaction reads committed, so what is read under the
// locks is what the last holder of each committed.
//
// An exit its device just confirmed, or had before the hold, is active. One it
// never confirmed is pending again: it waits for its first confirm, which
// takes its slot (claimProxyExitPinSlotInTx).
func reactivateHeldProxyExitInTx(ctx context.Context, tx server.PgTx, assignment *proxyExitAssignment, keys [][]byte, confirmed bool, now time.Time) bool {
	settings := GetUniqueExitSettings()
	if !tryLockUniqueExitProviderInTx(ctx, tx, assignment.ProviderClientId) ||
		!tryLockUniqueExitKeyInTx(ctx, tx, assignment.NetworkId, keys[0]) {
		return false
	}
	for _, key := range keys {
		if proxyExitKeyTakenInTx(ctx, tx, assignment.NetworkId, key, assignment.AssignmentId) {
			return false
		}
	}
	if settings.PinsPerProvider <= proxyExitSlotPinCountInTx(ctx, tx, assignment.ProviderClientId, assignment.AssignmentId, settings, now) {
		return false
	}
	var confirmedAt *time.Time
	if confirmed {
		confirmTime := now.UTC()
		confirmedAt = &confirmTime
	}
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE proxy_exit_assignment
			SET
				state = CASE WHEN COALESCE($2::timestamp, confirmed_at) IS NULL THEN 'pending' ELSE 'active' END,
				confirmed_at = COALESCE($2::timestamp, confirmed_at),
				egress_key = $3,
				failing_since = NULL,
				failing_reason = ''
			WHERE
				assignment_id = $1 AND
				state = 'replacing'
		`,
		assignment.AssignmentId,
		confirmedAt,
		keys[0],
	))
	if tag.RowsAffected() != 1 {
		return false
	}
	setProxyUniqueExitStateInTx(ctx, tx, assignment.ProxyClientId, ProxyExitStateAssigned, "", now)
	return true
}

// proxyExitProbe is a provider's latest egress probe, as the held lane reads
// it to give a held exit back to its proxy.
type proxyExitProbe struct {
	// the address the probe saw, keyed, the primary first, and under a
	// cutover's other secret when it has one
	keys        [][]byte
	countryCode string
	observedAt  time.Time
}

// The latest probe of each of providerClientIds that has one no older than
// since.
func loadProxyExitProbes(ctx context.Context, providerClientIds []server.Id, since time.Time) map[server.Id]*proxyExitProbe {
	probes := map[server.Id]*proxyExitProbe{}
	if len(providerClientIds) == 0 {
		return probes
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT client_id, egress_key, egress_key_alt, country_code, egress_key_observed_at
				FROM provider_egress_location
				WHERE
					client_id = ANY($1) AND
					egress_key IS NOT NULL AND
					$2 <= egress_key_observed_at
			`,
			providerClientIds,
			since.UTC(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				var key []byte
				var altKey []byte
				probe := &proxyExitProbe{}
				server.Raise(result.Scan(&clientId, &key, &altKey, &probe.countryCode, &probe.observedAt))
				probe.keys = append(probe.keys, key)
				if altKey != nil {
					probe.keys = append(probe.keys, altKey)
				}
				probes[clientId] = probe
			}
		})
	})
	return probes
}

// returns reports whether the probe shows a held exit's provider back. Only a
// probe taken after the exit failed does: an earlier one names the address
// from before, and a home that dropped its line often comes back with a new
// one, which another of the network's proxies may already have. A provider
// back on a new address must still be in the exit's country. An exit that its
// device could not reach comes back only when the device reaches it
// (ConfirmProxyExitKeys): a probe reaching it does not say the device can.
func (self *proxyExitProbe) returns(assignment *proxyExitAssignment) bool {
	if assignment.FailingSince == nil || assignment.FailingReason == ProxyExitReasonUnreachable {
		return false
	}
	if !assignment.FailingSince.Before(self.observedAt) {
		return false
	}
	return 0 <= uniqueExitKeyIndex(self.keys, assignment.EgressKey) || self.countryCode == assignment.CountryCode
}

// ReportProxyExitFailing marks the proxy's exit failing since now, unless it
// already is. The sweeper replaces it once the grace has passed.
func ReportProxyExitFailing(ctx context.Context, proxyClientId server.Id, assignmentId server.Id, reason string, now time.Time) {
	server.Db(ctx, func(conn server.PgConn) {
		server.RaisePgResult(conn.Exec(
			ctx,
			`
				UPDATE proxy_exit_assignment
				SET
					failing_since = COALESCE(failing_since, $3),
					failing_reason = CASE WHEN failing_reason = '' THEN $4 ELSE failing_reason END
				WHERE
					assignment_id = $1 AND
					proxy_client_id = $2 AND
					state IN ('pending', 'active')
			`,
			assignmentId,
			proxyClientId,
			now.UTC(),
			reason,
		))
	})
}

// The replacement

func proxyExitFailuresSince(ctx context.Context, column string, id server.Id, since time.Time) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			fmt.Sprintf(
				`
					SELECT count(*)
					FROM proxy_exit_assignment
					WHERE
						%s = $1 AND
						state = 'released' AND
						$2 <= released_at AND
						release_reason = ANY($3)
				`,
				column,
			),
			id,
			since.UTC(),
			proxyExitFailureReasons,
		).Scan(&count))
	})
	return
}

func networkUniqueExitProxyCount(ctx context.Context, networkId server.Id) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT count(*) FROM proxy_unique_exit WHERE network_id = $1`,
			networkId,
		).Scan(&count))
	})
	return
}

// networkReplacementBudget is how many automatic replacements a network may
// spend per hour: the share of its unique-exit proxies, at least one, so a
// regional outage does not churn the whole set at once.
func networkReplacementBudget(proxyCount int, settings *UniqueExitSettings) int {
	return max(1, int(math.Ceil(settings.MaxNetworkReplacementFractionPerHour*float64(proxyCount))))
}

func recentlyReleasedProviderIds(ctx context.Context, proxyClientId server.Id, since time.Time) []server.Id {
	clientIds := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT DISTINCT provider_client_id
				FROM proxy_exit_assignment
				WHERE
					proxy_client_id = $1 AND
					state = 'released' AND
					$2 <= released_at
			`,
			proxyClientId,
			since.UTC(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				server.Raise(result.Scan(&clientId))
				clientIds = append(clientIds, clientId)
			}
		})
	})
	return clientIds
}

// holdProxyExit keeps the proxy pinned to its failing exit, in the replacing
// state, with the reason the customer sees. The exit no longer holds the
// network's key, and takes no slot of its provider, except a strict proxy's
// confirmed exit for StrictHeldReserve from when it went down
// (proxyExitSlotCountsSql). An exit read as held that has gone back to its
// proxy since (reactivateHeldProxyExit) is not held again: what the caller
// found is about the hold, not about the exit now.
func holdProxyExit(ctx context.Context, assignment *proxyExitAssignment, failingReason string, state string, stateReason string, now time.Time) {
	readHeld := assignment.State == proxyExitAssignmentReplacing
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE proxy_exit_assignment
				SET
					state = 'replacing',
					failing_since = COALESCE(failing_since, $2),
					failing_reason = CASE WHEN $3 = '' THEN failing_reason ELSE $3 END
				WHERE
					assignment_id = $1 AND
					state IN ('pending', 'active', 'replacing') AND
					(state = 'replacing' OR NOT $4::boolean)
			`,
			assignment.AssignmentId,
			now.UTC(),
			failingReason,
			readHeld,
		))
		if tag.RowsAffected() == 0 {
			// returned to the proxy, or released, since it was read
			return
		}
		setProxyUniqueExitStateInTx(ctx, tx, assignment.ProxyClientId, state, stateReason, now)
	})
}

// What asks for a move, which decides its holds, its caps and its draw.
type proxyExitMove int

const (
	// the sweep's replacement of a failed exit: manual and strict modes hold
	// it, the replacement caps apply, best available is redrawn in the
	// country of the exit it replaces, and a proxy without supply is held
	proxyExitMoveSweep proxyExitMove = iota
	// a parked proxy used again (AllocateParkedProxyExit, the held lane): the
	// sweep's replacement of the failure it was parked with, without the
	// caps, which count failures as they happen and not the replacements a
	// proxy deferred while idle. Only an auto proxy is parked
	proxyExitMoveUnpark
	// the customer's rotate: no hold and no caps, drawn from the specs as
	// they are kept, and without supply the working exit is left untouched
	proxyExitMoveRotate
)

// replaceProxyExit moves a proxy to a new unique exit and returns it, or nil
// when the proxy stays where it is: manual mode, over a cap, or no supply, as
// move decides (proxyExitMove). removed reports a proxy whose client was
// removed before the move could commit: nothing is changed, and the sweeper
// releases its exit.
func replaceProxyExit(
	ctx context.Context,
	clientSession *session.ClientSession,
	config *proxyUniqueExitConfig,
	current *proxyExitAssignment,
	reason string,
	move proxyExitMove,
	settings *UniqueExitSettings,
	now time.Time,
) (next *proxyExitAssignment, removed bool) {
	rotate := move == proxyExitMoveRotate
	if move == proxyExitMoveSweep {
		switch config.ReplaceMode {
		case UniqueExitReplaceManual:
			holdProxyExit(ctx, current, reason, ProxyExitStateReplacing, ProxyExitReasonManual, now)
			return nil, false
		case UniqueExitReplaceStrict:
			// held like manual, with the failure the customer needs to know:
			// offline, unreachable, verdict, collision, exit_class or
			// ip_changed. A confirmed exit keeps its slot for
			// StrictHeldReserve, for its same address to reopen on
			holdProxyExit(ctx, current, reason, ProxyExitStateReplacing, reason, now)
			return nil, false
		}
		hourAgo := now.Add(-time.Hour)
		if settings.MaxReplacementsPerProxyPerHour <= proxyExitFailuresSince(ctx, "proxy_client_id", current.ProxyClientId, hourAgo) {
			holdProxyExit(ctx, current, reason, ProxyExitStateReplacing, ProxyExitReasonCap, now)
			return nil, false
		}
		budget := networkReplacementBudget(networkUniqueExitProxyCount(ctx, current.NetworkId), settings)
		if budget <= proxyExitFailuresSince(ctx, "network_id", current.NetworkId, hourAgo) {
			holdProxyExit(ctx, current, reason, ProxyExitStateReplacing, ProxyExitReasonCap, now)
			return nil, false
		}
	}

	exclude := append(
		[]server.Id{current.ProviderClientId},
		recentlyReleasedProviderIds(ctx, current.ProxyClientId, now.Add(-settings.ReleasedProviderExclusion))...,
	)
	drawSpecs := config.Specs
	if !rotate {
		// the sweeper, which no caller asks: best available is redrawn in
		// the country of the exit it replaces
		drawSpecs = uniqueExitSpecsInCountryOf(config.Specs, current.CountryCode, countryCodeLocationIds())
	}
	candidates, err := drawUniqueExitCandidates(ctx, clientSession, current.NetworkId, drawSpecs, exclude, config.ExitClass, settings, now, 8)
	if err != nil {
		glog.Infof("[upe]draw for proxy %s: %s\n", current.ProxyClientId, err)
	}
	if len(candidates) == 0 {
		countUniqueExitNoSupply(ctx, drawSpecs)
		switch move {
		case proxyExitMoveSweep:
			holdProxyExit(ctx, current, reason, ProxyExitStateNoSupply, ProxyExitReasonNoSupply, now)
		case proxyExitMoveUnpark:
			// held for supply, no longer parked: the held lane retries it while
			// it is in use, its back-off counted from now, when its searches
			// resume (uniqueExitHeldRetryWait), not from a failure days ago
			server.Tx(ctx, func(tx server.PgTx) {
				tag := server.RaisePgResult(tx.Exec(
					ctx,
					`
						UPDATE proxy_exit_assignment
						SET failing_since = $2
						WHERE
							assignment_id = $1 AND
							state = 'replacing'
					`,
					current.AssignmentId,
					now.UTC(),
				))
				if tag.RowsAffected() == 0 {
					// returned to the proxy, or moved, since it was read
					return
				}
				setProxyUniqueExitStateInTx(ctx, tx, current.ProxyClientId, ProxyExitStateNoSupply, ProxyExitReasonNoSupply, now)
			})
		}
		return nil, false
	}

	var proxyIds []server.Id
	var configJsons [][]byte
	// the mirror's write window starts with the transaction that repins the
	// config (setProxyDeviceConfigMirror)
	configReadTime := server.NowUtc()
	server.Tx(ctx, func(tx server.PgTx) {
		next = nil
		removed = false
		proxyIds, configJsons = nil, nil
		// a proxy removed since it was read is not moved: a rotate or a pass
		// that read it before a remove-client committed must not give it a
		// new live exit or repin its stored config
		if !lockActiveUniqueExitProxyInTx(ctx, tx, current.ProxyClientId, current.NetworkId) {
			removed = true
			return
		}
		live := loadLiveProxyExitAssignmentInTx(ctx, tx, current.ProxyClientId)
		if live == nil || live.AssignmentId != current.AssignmentId {
			// another writer moved the proxy first
			return
		}
		if !rotate && current.State == proxyExitAssignmentReplacing && live.State != proxyExitAssignmentReplacing {
			// the held exit went back to the proxy during the draw
			// (reactivateHeldProxyExit): the proxy keeps it
			return
		}
		// the current key stays this proxy's until the new exit commits, so a
		// replacement that finds every candidate taken can put it back
		if !tryLockUniqueExitKeyInTx(ctx, tx, live.NetworkId, live.EgressKey) {
			return
		}
		if !releaseProxyExitAssignmentInTx(ctx, tx, live, reason, now) {
			return
		}
		next = insertProxyExitAssignmentInTx(ctx, tx, current.NetworkId, current.ProxyClientId, candidates, settings, now)
		if next == nil {
			// every candidate was taken meanwhile: the proxy keeps its exit, as
			// it was, and holds its key's lock, so the key is still free
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE proxy_exit_assignment
					SET state = $2, released_at = NULL, release_reason = ''
					WHERE assignment_id = $1
				`,
				live.AssignmentId,
				live.State,
			))
			return
		}
		proxyIds, configJsons = setProxyDeviceConfigLocationInTx(
			ctx,
			tx,
			current.ProxyClientId,
			UniqueExitPinnedLocation(next.ProviderClientId, next.CountryCode),
		)
		setProxyUniqueExitStateInTx(ctx, tx, current.ProxyClientId, ProxyExitStateAssigned, "", now)
	})
	for i, proxyId := range proxyIds {
		server.HandleError(func() {
			setProxyDeviceConfigMirror(ctx, proxyId, configJsons[i], configReadTime)
		})
	}
	if next != nil {
		observeProxyExitLifetime(current, now)
		proxyUniqueExitReplacements.WithLabelValues(reason).Inc()
	}
	return next, removed
}

// The api's view

// GetProxyExits reports the exit of each unique-exit proxy among
// proxyClientIds. A proxy without unique exit is absent.
func GetProxyExits(ctx context.Context, proxyClientIds []server.Id) map[server.Id]*ProxyExit {
	exits := map[server.Id]*ProxyExit{}
	configs := loadProxyUniqueExitConfigs(ctx, proxyClientIds)
	if len(configs) == 0 {
		return exits
	}
	configIds := make([]server.Id, 0, len(configs))
	for proxyClientId := range configs {
		configIds = append(configIds, proxyClientId)
	}
	assignments := map[server.Id]*proxyExitAssignment{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT `+proxyExitAssignmentColumns+`
				FROM proxy_exit_assignment
				WHERE
					proxy_client_id = ANY($1) AND
					state IN ('pending', 'active', 'replacing')
			`,
			configIds,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				assignment := scanProxyExitAssignment(result.Scan)
				assignments[assignment.ProxyClientId] = assignment
			}
		})
	})
	locationIds := []server.Id{}
	for _, assignment := range assignments {
		if assignment.LocationId != nil {
			locationIds = append(locationIds, *assignment.LocationId)
		}
	}
	locations := map[server.Id]*Location{}
	if 0 < len(locationIds) {
		locations = GetLocations(ctx, locationIds)
	}
	for proxyClientId, config := range configs {
		exit := &ProxyExit{
			State:       ProxyExitStateNoSupply,
			ReplaceMode: config.ReplaceMode,
			StateReason: config.StateReason,
			ExitClass:   config.ExitClass,
		}
		if assignment, ok := assignments[proxyClientId]; ok {
			exitId := assignment.AssignmentId
			exitSince := assignment.AssignedAt
			exit.ExitId = &exitId
			exit.ExitSince = &exitSince
			exit.CountryCode = assignment.CountryCode
			if assignment.LocationId != nil {
				if location, ok := locations[*assignment.LocationId]; ok && location != nil {
					exit.City = location.City
					exit.Region = location.Region
					if exit.CountryCode == "" {
						exit.CountryCode = location.CountryCode
					}
				}
			}
			exit.State, exit.StateReason = proxyExitApiState(
				config.ReplaceMode,
				config.State,
				config.StateReason,
				assignment.State,
				assignment.FailingReason,
			)
		}
		exits[proxyClientId] = exit
	}
	return exits
}

// proxyExitApiState is the state and reason the api reports for a proxy's
// live assignment, from the proxy's replace mode and state and the
// assignment's state and failing reason.
//
// A strict proxy carries traffic only through an exit it has confirmed and
// that is not failing: its device's gate (proxy/proxy_unique_exit.go) closes
// whenever the assignment is not active or carries a failing reason. So a
// strict exit is reported assigned only then. Before its first confirm it is
// pending, and from the moment it is marked failing it is held: replacing,
// with the failure as its reason, through the replacement grace and not only
// once the sweeper holds it. Reporting it assigned there showed its location
// as if it carried traffic while the device refused every connection.
//
// An auto or manual proxy has no gate, and its pending or failing exit is
// reported assigned until the sweeper replaces or holds it, as before. A
// parked auto proxy (proxyUniqueExitStateParked) is replacing, with its
// exit's failure as the reason: it gets its new exit when it is used again.
func proxyExitApiState(
	replaceMode string,
	proxyState string,
	proxyStateReason string,
	assignmentState string,
	failingReason string,
) (state string, stateReason string) {
	switch assignmentState {
	case proxyExitAssignmentPending, proxyExitAssignmentActive:
		if replaceMode == UniqueExitReplaceStrict {
			if failingReason != "" {
				return ProxyExitStateReplacing, failingReason
			}
			if assignmentState == proxyExitAssignmentPending {
				return ProxyExitStatePending, ""
			}
		}
		return ProxyExitStateAssigned, ""
	default:
		state = ProxyExitStateReplacing
		if proxyState == ProxyExitStateNoSupply {
			state = ProxyExitStateNoSupply
		}
		stateReason = proxyStateReason
		if stateReason == "" {
			stateReason = failingReason
		}
		return state, stateReason
	}
}

// Creation, from auth-client

type uniqueExitCreatePlan struct {
	replaceMode string
	specs       []*ProviderSpec
	exitClass   string
	candidates  []*uniqueExitCandidate
	settings    *UniqueExitSettings
}

func uniqueExitNoSupplyError(exitClass string) *AuthNetworkClientError {
	if exitClass == ExitClassResidential {
		return &AuthNetworkClientError{
			NoUniqueSupply: true,
			Message:        "No unique residential exit IP is available in this location right now. Try more locations, or try again later.",
		}
	}
	return &AuthNetworkClientError{
		NoUniqueSupply: true,
		Message:        "No unique exit IP is available in this location right now. Try another location, or best available.",
	}
}

// The country label of a draw that names no one country we know: several
// countries, a location group, or a location without a country.
const uniqueExitOtherCountry = "other"

// uniqueExitCountryLabel is the metric label of a draw from places in
// countryCodes: their two-letter code when they are all in one country of
// known (countryCodeLocationIds), and uniqueExitOtherCountry otherwise, so the
// label takes no more values than there are countries.
func uniqueExitCountryLabel(countryCodes []string, known map[string]server.Id) string {
	label := ""
	for _, countryCode := range countryCodes {
		countryCode = strings.ToLower(strings.TrimSpace(countryCode))
		if _, ok := known[countryCode]; !ok || len(countryCode) != 2 || (label != "" && label != countryCode) {
			return uniqueExitOtherCountry
		}
		label = countryCode
	}
	if label == "" {
		return uniqueExitOtherCountry
	}
	return label
}

// The country of each place a draw reads its specs from: best available is the
// US, as the draw reads it (uniqueExitDrawSpecs), and a spec that is not a
// location has none. A location is read from the process's location directory,
// or the database for one the directory does not hold yet.
func uniqueExitSpecCountryCodes(ctx context.Context, specs []*ProviderSpec) []string {
	countryCodes := make([]string, 0, len(specs))
	snapshot := currentLocationDirectory.snapshot.Load()
	unread := []server.Id{}
	for _, spec := range specs {
		switch {
		case spec != nil && spec.BestAvailable:
			countryCodes = append(countryCodes, "us")
		case spec != nil && spec.LocationId != nil:
			if snapshot != nil {
				if entry := snapshot.entries[*spec.LocationId]; entry != nil {
					countryCodes = append(countryCodes, entry.CountryCode)
					continue
				}
			}
			unread = append(unread, *spec.LocationId)
		default:
			countryCodes = append(countryCodes, "")
		}
	}
	if 0 < len(unread) {
		locations := GetLocations(ctx, unread)
		for _, locationId := range unread {
			countryCode := ""
			if location := locations[locationId]; location != nil {
				countryCode = location.CountryCode
			}
			countryCodes = append(countryCodes, countryCode)
		}
	}
	return countryCodes
}

// countUniqueExitNoSupply counts a draw from specs that found no exit the
// network could take, by the country it was asked in and never by the network.
// A country that cannot be read counts as uniqueExitOtherCountry: the caller's
// answer does not fail for a label.
func countUniqueExitNoSupply(ctx context.Context, specs []*ProviderSpec) {
	country := uniqueExitOtherCountry
	server.HandleError(func() {
		country = uniqueExitCountryLabel(uniqueExitSpecCountryCodes(ctx, specs), countryCodeLocationIds())
	})
	proxyUniqueExitAllocations.WithLabelValues("no_supply", country).Inc()
}

// planUniqueExitCreate decides a unique-exit create before anything is
// created: Pro only, a location that is not one provider, and at least one exit
// the network can take, of the proxy's exit class. admitSearch counts the
// create toward the network's create rate before the draw, and refuses it over
// the rate. So a refusal without supply spends the rate, as a create does, and
// any other refusal here spends nothing.
func planUniqueExitCreate(
	clientSession *session.ClientSession,
	proxyConfig *ProxyConfig,
	deviceState *ProxyDeviceState,
	admitSearch func() *AuthNetworkClientError,
) (*uniqueExitCreatePlan, *AuthNetworkClientError) {
	var location *sdk.ConnectLocation
	if deviceState != nil {
		location = deviceState.Location
	}
	replaceMode := proxyConfig.UniqueExitReplace
	switch replaceMode {
	case "":
		replaceMode = UniqueExitReplaceAuto
	case UniqueExitReplaceAuto, UniqueExitReplaceManual, UniqueExitReplaceStrict:
	default:
		return nil, &AuthNetworkClientError{
			Message: `unique_exit_replace must be "auto", "manual" or "strict".`,
		}
	}
	if err := ValidateExitClass(proxyConfig.ExitClass); err != nil {
		return nil, &AuthNetworkClientError{Message: err.Error()}
	}
	networkId := clientSession.ByJwt.NetworkId
	if !IsProFresh(clientSession.Ctx, &networkId) {
		return nil, &AuthNetworkClientError{
			UpgradeRequired: true,
			Message:         "Unique exit IPs are a UR Pro feature. Upgrade to UR Pro to create unique-exit proxies.",
			agentMessage:    "The network's plan doesn't include unique exit IPs. A person can add a plan at " + agentPlanUrl + ".",
		}
	}
	settings := GetUniqueExitSettings()
	var specs []*ProviderSpec
	var err error
	if 0 < len(proxyConfig.ExitLocationIds) {
		// the set of places the exit may be drawn from takes the device
		// location's place
		specs, err = UniqueExitLocationSpecs(clientSession.Ctx, proxyConfig.ExitLocationIds, settings)
	} else {
		specs, err = UniqueExitProviderSpecs(location)
	}
	if err != nil {
		return nil, &AuthNetworkClientError{Message: err.Error()}
	}
	if refusal := admitSearch(); refusal != nil {
		return nil, refusal
	}
	candidates, err := drawUniqueExitCandidates(
		clientSession.Ctx,
		clientSession,
		networkId,
		specs,
		nil,
		proxyConfig.ExitClass,
		settings,
		server.NowUtc(),
		16,
	)
	if err != nil {
		glog.Infof("[upe]draw for network %s: %s\n", networkId, err)
	}
	if len(candidates) == 0 {
		countUniqueExitNoSupply(clientSession.Ctx, specs)
		return nil, uniqueExitNoSupplyError(proxyConfig.ExitClass)
	}
	return &uniqueExitCreatePlan{
		replaceMode: replaceMode,
		specs:       specs,
		exitClass:   proxyConfig.ExitClass,
		candidates:  candidates,
		settings:    settings,
	}, nil
}

// The exit a create answers with, read inside the create's transaction and on
// its connection: a second one, asked for while the first is held, waits for
// other creates that wait the same way once they hold the whole pool.
func proxyExitFromAssignmentInTx(ctx context.Context, tx server.PgTx, assignment *proxyExitAssignment, replaceMode string, exitClass string) *ProxyExit {
	exitId := assignment.AssignmentId
	exitSince := assignment.AssignedAt
	// a new exit is pending: a strict one reports it (proxyExitApiState)
	state, stateReason := proxyExitApiState(replaceMode, ProxyExitStateAssigned, "", assignment.State, assignment.FailingReason)
	exit := &ProxyExit{
		ExitId:      &exitId,
		CountryCode: assignment.CountryCode,
		ExitSince:   &exitSince,
		State:       state,
		StateReason: stateReason,
		ReplaceMode: replaceMode,
		ExitClass:   exitClass,
	}
	if assignment.LocationId != nil {
		if location, ok := getLocationsWithQuery(ctx, tx, []server.Id{*assignment.LocationId})[*assignment.LocationId]; ok && location != nil {
			exit.City = location.City
			exit.Region = location.Region
			if exit.CountryCode == "" {
				exit.CountryCode = location.CountryCode
			}
		}
	}
	return exit
}

// Rotate

type RotateProxyExitArgs struct {
	ClientId server.Id `json:"client_id"`
}

type RotateProxyExitResult struct {
	Exit  *ProxyExit            `json:"exit,omitempty"`
	Error *RotateProxyExitError `json:"error,omitempty"`
}

type RotateProxyExitError struct {
	Message        string `json:"message"`
	NoUniqueSupply bool   `json:"no_unique_supply,omitempty"`
	RateLimited    bool   `json:"rate_limited,omitempty"`
}

var uniqueExitRotateNow = server.NowUtc

func Testing_SetUniqueExitRotateNow(now func() time.Time) func() {
	previous := uniqueExitRotateNow
	uniqueExitRotateNow = now
	return func() {
		uniqueExitRotateNow = previous
	}
}

// The rotate limits count rotations: at most one per RotateMinInterval bucket
// and RotatesPerDay a UTC day, per proxy (connect/api/bringyour.yml
// rate_limited: "The proxy rotated in the last minute, or 60 times today"). A
// rotate reserves both before it moves the proxy and gives both back when the
// proxy does not move, so a refused call, or one without supply, spends
// nothing. Each counter is one redis key, so one cluster slot:
//   - upe-rot-<proxy>-<bucket> is the bucket's slot, taken with SET NX: of
//     concurrent rotates of one proxy, one holds it and the rest are refused;
//   - upe-rotd-<proxy>-<day> counts the day's rotations, reserved by a script
//     that takes one only below the limit.
//
// Api instances still on the INCR counters during a roll share the keys: their
// INCR of a held slot refuses. A redis failure allows the rotate, as the
// create rate does.
type rotateReservation struct {
	bucketKey string
	dayKey    string
	// what the reservation holds
	bucket bool
	day    bool
}

// KEYS[1] is the day's count, ARGV[1] the day's limit and ARGV[2] the count's
// ttl in seconds. Takes one of the day's rotations and answers 1, or answers 0
// at the limit and changes nothing.
var rotateDayReserveScript = redis.NewScript(`
local count = tonumber(redis.call('GET', KEYS[1]) or '0')
if tonumber(ARGV[1]) <= count then
  return 0
end
redis.call('INCR', KEYS[1])
redis.call('EXPIRE', KEYS[1], tonumber(ARGV[2]))
return 1
`)

// KEYS[1] is the day's count. Gives back one rotation, never below zero.
var rotateDayReleaseScript = redis.NewScript(`
if 0 < tonumber(redis.call('GET', KEYS[1]) or '0') then
  redis.call('DECR', KEYS[1])
end
return 1
`)

// a day's count outlives its day, for a rotate near midnight
const rotateDayCountTtl = 48 * time.Hour

// a reservation is given back even when the request that took it has ended
const rotateReleaseTimeout = 5 * time.Second

// reserveRotate takes the proxy's slot in now's bucket and one of the day's
// rotations, or neither: allowed is false, and nothing is held, when the
// bucket's slot is taken or the day is at its limit. A callback rerun after a
// lost reply finds the slot it took and refuses; that errs toward refusing,
// for one bucket.
func reserveRotate(ctx context.Context, proxyClientId server.Id, now time.Time, settings *UniqueExitSettings) (reservation *rotateReservation, allowed bool) {
	return reserveRotateCounts(
		ctx,
		"upe-rot",
		"upe-rotd",
		proxyClientId,
		now,
		settings.RotateMinInterval,
		settings.RotatesPerDay,
	)
}

// reserveRotate under the key prefixes and limits of one kind of rotation, so
// each kind counts on its own.
func reserveRotateCounts(
	ctx context.Context,
	bucketKeyPrefix string,
	dayKeyPrefix string,
	proxyClientId server.Id,
	now time.Time,
	minInterval time.Duration,
	rotatesPerDay int,
) (reservation *rotateReservation, allowed bool) {
	bucketSeconds := max(1, int64(minInterval/time.Second))
	reservation = &rotateReservation{
		bucketKey: fmt.Sprintf("%s-%s-%d", bucketKeyPrefix, proxyClientId, now.Unix()/bucketSeconds),
		dayKey:    fmt.Sprintf("%s-%s-%d", dayKeyPrefix, proxyClientId, now.Unix()/86400),
	}
	allowed = true
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			// the slot holds the integer 1, so the old code's INCR of a held
			// slot reads 2 and refuses
			set, err := r.SetNX(ctx, reservation.bucketKey, 1, 2*time.Duration(bucketSeconds)*time.Second).Result()
			server.Raise(err)
			if !set {
				allowed = false
				return
			}
			reservation.bucket = true
			taken, err := rotateDayReserveScript.Run(
				ctx,
				r,
				[]string{reservation.dayKey},
				rotatesPerDay,
				int64(rotateDayCountTtl/time.Second),
			).Int()
			server.Raise(err)
			if taken == 0 {
				allowed = false
				return
			}
			reservation.day = true
		})
	})
	if !allowed {
		// the day was at its limit: give back the bucket's slot
		reservation.release(ctx)
	}
	return
}

// release gives back what the reservation holds. A redis failure here leaves
// the counts one rotation high until their keys expire, which errs toward
// refusing.
func (self *rotateReservation) release(ctx context.Context) {
	if !self.bucket && !self.day {
		return
	}
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rotateReleaseTimeout)
	defer cancel()
	server.HandleError(func() {
		server.Redis(releaseCtx, func(r server.RedisClient) {
			if self.day {
				server.Raise(rotateDayReleaseScript.Run(releaseCtx, r, []string{self.dayKey}).Err())
				self.day = false
			}
			if self.bucket {
				server.Raise(r.Del(releaseCtx, self.bucketKey).Err())
				self.bucket = false
			}
		})
	})
}

// The answer for a client_id that is not a unique-exit proxy of the caller's
// network (connect/api/bringyour.yml), including a removed proxy.
func rotateNotAUniqueExitProxy() *RotateProxyExitResult {
	return &RotateProxyExitResult{
		Error: &RotateProxyExitError{Message: "Not a unique-exit proxy of this network."},
	}
}

// RotateProxyExit moves a unique-exit proxy to a new unique exit on the
// customer's request. Without another exit to take, the proxy keeps its
// current one.
func RotateProxyExit(rotate *RotateProxyExitArgs, clientSession *session.ClientSession) (*RotateProxyExitResult, error) {
	ctx := clientSession.Ctx
	settings := GetUniqueExitSettings()
	now := uniqueExitRotateNow()
	config := loadProxyUniqueExitConfigs(ctx, []server.Id{rotate.ClientId})[rotate.ClientId]
	if config == nil || config.NetworkId != clientSession.ByJwt.NetworkId {
		return rotateNotAUniqueExitProxy(), nil
	}
	if callerClientId := clientSession.ByJwt.ClientId; callerClientId != nil && *callerClientId != rotate.ClientId {
		// a client token may rotate only itself; the network token rotates any
		// of the network's proxies
		return rotateNotAUniqueExitProxy(), nil
	}
	// a removed proxy keeps its row and its exit until the sweeper releases
	// them, but it is no longer one of the network's proxies
	if !uniqueExitProxyActive(ctx, rotate.ClientId, config.NetworkId) {
		return rotateNotAUniqueExitProxy(), nil
	}
	current := loadLiveProxyExitAssignment(ctx, rotate.ClientId)
	if current == nil {
		return rotateNotAUniqueExitProxy(), nil
	}
	reservation, allowed := reserveRotate(ctx, rotate.ClientId, now, settings)
	if !allowed {
		return &RotateProxyExitResult{
			Error: &RotateProxyExitError{
				RateLimited: true,
				Message:     fmt.Sprintf("A proxy's exit can be rotated once a minute and %d times a day.", settings.RotatesPerDay),
			},
		}, nil
	}
	rotated := false
	defer func() {
		if !rotated {
			// only rotations count: a rotate that did not move the proxy (no
			// supply, removed, another writer first, or an error) gives back
			// its reservation
			reservation.release(ctx)
		}
	}()
	next, removed := replaceProxyExit(ctx, clientSession, config, current, ProxyExitReasonRotate, proxyExitMoveRotate, settings, now)
	if removed {
		return rotateNotAUniqueExitProxy(), nil
	}
	if next == nil {
		return &RotateProxyExitResult{
			Error: &RotateProxyExitError{
				NoUniqueSupply: true,
				Message:        "No other unique exit IP is available in this location right now. The proxy keeps its current exit.",
			},
		}, nil
	}
	rotated = true
	return &RotateProxyExitResult{
		Exit: GetProxyExits(ctx, []server.Id{rotate.ClientId})[rotate.ClientId],
	}, nil
}

// The sweeper
//
// Two tasks walk the live assignments, each in the walk's order with a cursor
// of its own (HOSTED-PROXY-UNIQUE-EXIT.md §13.3):
//   - the health pass (SweepProxyExits) walks the pending and active exits,
//     the ones that carry or may carry traffic. It reads their providers'
//     signals, and marks, moves (auto) or holds (manual, strict) an exit that
//     failed;
//   - the held lane (RetryHeldProxyExits) walks the held exits (replacing).
//     It gives a held auto proxy its exit back once the provider is back, and
//     otherwise searches for another once its wait is over
//     (uniqueExitHeldRetryWait).
//
// Both release the exit of a removed proxy. Each lane owns its states, so no
// exit is decided by both. An exit passes from the health pass to the held
// lane when it is held, and a move hands the new exit back.
//
// Until 2026-12-04 one walk did both. A retry is a replacement search, about
// 90 ms on Main, and about 23,200 held proxies were due at every pass: a pass
// took 31 to 41 minutes, and an exit that failed waited that long to be
// reached. The health pass makes no search for a held proxy, so it walks every
// pending and active exit in seconds; the held lane keeps the retries' pace.

// Liveness and verdicts, injectable for tests. Production reads the provider
// liveness lease (offline providers, failing open on unknown) and the hard
// exclusions find-providers2 applies (blackhole and TLS authentication).
var uniqueExitProviderOffline = func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
	offline, _, err := getProviderLivenessExclusions(ctx, nil, clientIds, now)
	return offline, err
}

var uniqueExitProviderExcluded = getProviderHardExclusions

func Testing_SetUniqueExitProviderSignals(
	offline func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error),
	excluded func(ctx context.Context, clientIds []server.Id) (map[server.Id]bool, error),
) func() {
	previousOffline, previousExcluded := uniqueExitProviderOffline, uniqueExitProviderExcluded
	uniqueExitProviderOffline, uniqueExitProviderExcluded = offline, excluded
	return func() {
		uniqueExitProviderOffline, uniqueExitProviderExcluded = previousOffline, previousExcluded
	}
}

// What one run of either lane did.
type ProxyExitSweepResult struct {
	// assignments that are not released, all of them, as the run ended: set by
	// the health pass, which sets the gauges
	LiveCount int `json:"live_count"`
	// assignments this run walked
	WalkedCount        int `json:"walked_count"`
	MarkedFailingCount int `json:"marked_failing_count"`
	ClearedCount       int `json:"cleared_count"`
	ReplacedCount      int `json:"replaced_count"`
	HeldCount          int `json:"held_count"`
	// released assignments whose exit this run stripped, and held ones whose
	// key it scrubbed because their provider is gone (stripReleasedProxyExits)
	StrippedCount int `json:"stripped_count"`
	ScrubbedCount int `json:"scrubbed_count"`
	// held proxies whose next replacement search was not due yet
	HeldWaitingCount int `json:"held_waiting_count"`
	KeyUpdatedCount  int `json:"key_updated_count"`
	ReleasedCount    int `json:"released_count"`
	DeletedCount     int `json:"deleted_count"`
	// idle auto proxies this run parked (UniqueExitSettings.IdleParkAfter),
	// parked proxies it left parked, still idle, and parked proxies in use
	// again it moved to a new exit
	ParkedCount     int `json:"parked_count"`
	ParkedIdleCount int `json:"parked_idle_count"`
	UnparkedCount   int `json:"unparked_count"`
	// held auto proxies this run gave their exit back to, its provider being
	// back (reactivateHeldProxyExit)
	ReturnedCount int `json:"returned_count"`
	// where the next run resumes: set when this run stopped at its walk time,
	// its batch size or its context, nil when it walked past the newest
	// assignment and the next run starts again at the oldest
	Next *ProxyExitSweepCursor `json:"next,omitempty"`
}

// ProxyExitSweepCursor is the last assignment a sweep run walked, in the
// walk's order: assigned_at, then assignment_id, which breaks the ties of
// assignments created together. The next run resumes after it. It travels in
// the sweep task's args, as the contract expiry's cursor does.
type ProxyExitSweepCursor struct {
	AssignedAt   time.Time `json:"assigned_at"`
	AssignmentId server.Id `json:"assignment_id"`
}

var uniqueExitSupplyGaugeAt atomic.Int64

// The clock a sweep measures its walk time by, and adds to the run's now as
// the walk goes on. Tests replace it.
var uniqueExitSweepClock = server.NowUtc

func Testing_SetUniqueExitSweepClock(clock func() time.Time) func() {
	previous := uniqueExitSweepClock
	uniqueExitSweepClock = clock
	return func() {
		uniqueExitSweepClock = previous
	}
}

// The assignment states each lane walks, as SQL literals. With literals the
// planner proves the live assigned_at index's predicate in a generic plan too,
// which a parameter would not let it do.
const (
	proxyExitSweepHealthStatesSql = `'pending', 'active'`
	proxyExitSweepHeldStatesSql   = `'replacing'`
)

// proxyExitSweepWalkSql is a lane's read of its next page: $1 is the limit,
// and with a cursor $2 and $3 are its assigned_at and assignment id. The bound
// on assigned_at lets the live assigned_at index start the scan at the cursor.
func proxyExitSweepWalkSql(statesSql string, cursor bool) string {
	if !cursor {
		return `
			SELECT ` + proxyExitAssignmentColumns + `
			FROM proxy_exit_assignment
			WHERE state IN (` + statesSql + `)
			ORDER BY assigned_at, assignment_id
			LIMIT $1
		`
	}
	return `
		SELECT ` + proxyExitAssignmentColumns + `
		FROM proxy_exit_assignment
		WHERE
			state IN (` + statesSql + `) AND
			$2 <= assigned_at AND
			($2 < assigned_at OR $3 < assignment_id)
		ORDER BY assigned_at, assignment_id
		LIMIT $1
	`
}

// loadLiveProxyExitAssignments reads up to limit assignments in the states of
// statesSql, one of the lanes' lists, in the walk's order, after the cursor,
// or from the oldest for a nil cursor.
func loadLiveProxyExitAssignments(ctx context.Context, statesSql string, after *ProxyExitSweepCursor, limit int) []*proxyExitAssignment {
	assignments := []*proxyExitAssignment{}
	query := proxyExitSweepWalkSql(statesSql, false)
	args := []any{limit}
	if after != nil {
		query = proxyExitSweepWalkSql(statesSql, true)
		args = append(args, after.AssignedAt.UTC(), after.AssignmentId)
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, query, args...)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				assignments = append(assignments, scanProxyExitAssignment(result.Scan))
			}
		})
	})
	return assignments
}

// uniqueExitHeldRetryWait is how long a held proxy waits after its last hold
// before its next replacement search. A proxy held because the search found
// no unique exit waits as long as it has been held so far, from its exit's
// first failure to that hold, so repeated empty searches back off
// geometrically (5, 5, 10, 20 minutes, ...) up to
// HeldNoSupplyRetryMaxInterval. Every wait is at least HeldRetryInterval, and
// a proxy held for a cap waits just that: the caps free up within the hour.
func uniqueExitHeldRetryWait(config *proxyUniqueExitConfig, assignment *proxyExitAssignment, settings *UniqueExitSettings) time.Duration {
	wait := settings.HeldRetryInterval
	if config.State != ProxyExitStateNoSupply || assignment.FailingSince == nil {
		return wait
	}
	held := config.UpdateTime.Sub(*assignment.FailingSince)
	return max(wait, min(held, settings.HeldNoSupplyRetryMaxInterval))
}

// walkProxyExitAssignments is one run of a lane. It walks the assignments in
// the states of statesSql in order from after the cursor (nil: the oldest),
// SweepPageSize at a time, and stops at SweepWalkTime, at batchSize or when
// its context ends. sweep.Next is set to where the next run resumes, and left
// nil when the walk passed the newest assignment. For each page, readPage
// reads what the page's decisions need, together, and returns the decision
// for one assignment. One assignment's failure (a lock timeout, a lost
// connection) does not stop the walk. Every run walks at least one
// assignment.
//
// The walk stops by itself inside the run's bound (SweepMaxTime), so the run
// ends through its Post, which carries the cursor on: a run the bound cuts
// never reaches its Post, and its rerun starts again where it started.
//
// now is the run's start; each assignment is decided at now plus the time the
// walk has taken by the sweep's clock, so a long walk neither marks a failure
// in the past nor shortens a grace. It returns the time the walk ended.
func walkProxyExitAssignments(
	ctx context.Context,
	now time.Time,
	settings *UniqueExitSettings,
	after *ProxyExitSweepCursor,
	statesSql string,
	batchSize int,
	sweep *ProxyExitSweepResult,
	readPage func(live []*proxyExitAssignment, pageNow time.Time) (decide func(assignment *proxyExitAssignment, now time.Time)),
) (endNow time.Time) {
	walkStart := uniqueExitSweepClock()
	// the walk's decision time, and whether its walk time is left
	walkNow := func() (time.Time, bool) {
		elapsed := max(0, uniqueExitSweepClock().Sub(walkStart))
		return now.Add(elapsed), elapsed < settings.SweepWalkTime
	}
	batchSize = max(1, batchSize)
	pageSize := max(1, settings.SweepPageSize)
	position := after
	for {
		pageNow, inTime := walkNow()
		if 0 < sweep.WalkedCount && (!inTime || ctx.Err() != nil) {
			sweep.Next = position
			break
		}
		limit := min(pageSize, batchSize-sweep.WalkedCount)
		live := loadLiveProxyExitAssignments(ctx, statesSql, position, limit)
		if len(live) == 0 {
			// past the newest assignment: the next run starts at the oldest
			break
		}
		decide := readPage(live, pageNow)
		stopped := false
		for _, assignment := range live {
			assignmentNow, inTime := walkNow()
			if 0 < sweep.WalkedCount && (!inTime || ctx.Err() != nil) {
				stopped = true
				break
			}
			if r := server.HandleError(func() {
				decide(assignment, assignmentNow)
			}); r != nil {
				glog.Infof("[upe]sweep proxy %s: %v\n", assignment.ProxyClientId, r)
			}
			position = &ProxyExitSweepCursor{
				AssignedAt:   assignment.AssignedAt,
				AssignmentId: assignment.AssignmentId,
			}
			sweep.WalkedCount += 1
		}
		if stopped || (len(live) == limit && batchSize <= sweep.WalkedCount) {
			sweep.Next = position
			break
		}
		if len(live) < limit {
			// past the newest assignment: the next run starts at the oldest
			break
		}
	}
	endNow, _ = walkNow()
	return
}

// proxyExitSweepMoves moves, holds and releases exits for one run of a lane,
// and counts what it did. A replacement draws under one session per network,
// kept for the run; close cancels them. Not safe for concurrent use.
type proxyExitSweepMoves struct {
	ctx      context.Context
	settings *UniqueExitSettings
	sweep    *ProxyExitSweepResult
	sessions map[server.Id]*session.ClientSession
}

func newProxyExitSweepMoves(ctx context.Context, settings *UniqueExitSettings, sweep *ProxyExitSweepResult) *proxyExitSweepMoves {
	return &proxyExitSweepMoves{
		ctx:      ctx,
		settings: settings,
		sweep:    sweep,
		sessions: map[server.Id]*session.ClientSession{},
	}
}

// The network's draw session for the run.
func (self *proxyExitSweepMoves) networkSession(networkId server.Id) *session.ClientSession {
	networkSession, ok := self.sessions[networkId]
	if !ok {
		networkSession = session.NewLocalClientSession(self.ctx, "0.0.0.0:0", &session.ByJwt{NetworkId: networkId})
		self.sessions[networkId] = networkSession
	}
	return networkSession
}

// replace moves the proxy to a new exit, or holds it (manual, strict, a cap,
// no supply). An idle auto proxy (uniqueExitIdleProxyClientIds) is parked
// instead, with no draw. now is the assignment's decision time.
func (self *proxyExitSweepMoves) replace(config *proxyUniqueExitConfig, assignment *proxyExitAssignment, reason string, idle bool, now time.Time) {
	if idle && config.ReplaceMode == UniqueExitReplaceAuto {
		self.park(assignment, reason, now)
		return
	}
	next, removed := replaceProxyExit(self.ctx, self.networkSession(assignment.NetworkId), config, assignment, reason, proxyExitMoveSweep, self.settings, now)
	switch {
	case next != nil:
		self.sweep.ReplacedCount += 1
	case removed:
		// removed since this run read the active proxies: the next run
		// releases its exit
	default:
		self.sweep.HeldCount += 1
	}
}

// park holds an idle auto proxy's failed exit with the failure as its reason,
// and draws nothing: the held exit takes no slot of its provider and no key of
// its network, and the held lane leaves the proxy parked while it stays idle.
// It gets a new exit when it is used again (AllocateParkedProxyExit, unpark).
func (self *proxyExitSweepMoves) park(assignment *proxyExitAssignment, reason string, now time.Time) {
	holdProxyExit(self.ctx, assignment, reason, proxyUniqueExitStateParked, reason, now)
	self.sweep.ParkedCount += 1
}

// unpark moves a parked proxy that is in use again to a new exit, or holds it
// for supply (proxyExitMoveUnpark).
func (self *proxyExitSweepMoves) unpark(config *proxyUniqueExitConfig, assignment *proxyExitAssignment, now time.Time) {
	next, removed := replaceProxyExit(self.ctx, self.networkSession(assignment.NetworkId), config, assignment, ProxyExitReasonParked, proxyExitMoveUnpark, self.settings, now)
	switch {
	case next != nil:
		self.sweep.UnparkedCount += 1
	case removed:
	default:
		self.sweep.HeldCount += 1
	}
}

// The idle hosted proxies among proxyClientIds at now, whose failed exits are
// parked (UniqueExitSettings.IdleParkAfter): a hosted device, which a device's
// own exit (client_unique_exit_model.go) has none of, and no traffic and no
// connect for IdleParkAfter. network_client.contract_time is stamped as the
// proxy's window clients create contracts, and auth_time at its creation and
// as its clients connect, each at most once an hour, so both older than the
// window is a proxy nobody used. One read by the clients' primary key, and the
// hosted device by its index. Nothing is idle when IdleParkAfter is not
// positive, and a client that is gone is not idle: its exit is released.
func uniqueExitIdleProxyClientIds(ctx context.Context, proxyClientIds []server.Id, settings *UniqueExitSettings, now time.Time) map[server.Id]bool {
	idle := map[server.Id]bool{}
	if len(proxyClientIds) == 0 || settings.IdleParkAfter <= 0 {
		return idle
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_client.client_id
				FROM network_client
				WHERE
					network_client.client_id = ANY($1) AND
					network_client.active AND
					network_client.auth_time < $2 AND
					(network_client.contract_time IS NULL OR network_client.contract_time < $2) AND
					EXISTS (
						SELECT 1
						FROM proxy_device_config
						WHERE proxy_device_config.client_id = network_client.client_id
					)
			`,
			proxyClientIds,
			now.UTC().Add(-settings.IdleParkAfter),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				server.Raise(result.Scan(&clientId))
				idle[clientId] = true
			}
		})
	})
	return idle
}

// release ends a removed proxy's exit, whatever its state, and the proxy's
// unique-exit row.
func (self *proxyExitSweepMoves) release(assignment *proxyExitAssignment, now time.Time) {
	released := false
	server.Tx(self.ctx, func(tx server.PgTx) {
		released = releaseProxyExitAssignmentInTx(self.ctx, tx, assignment, ProxyExitReasonProxyRemoved, now)
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`DELETE FROM proxy_unique_exit WHERE proxy_client_id = $1`,
			assignment.ProxyClientId,
		))
	})
	if released {
		observeProxyExitLifetime(assignment, now)
	}
	self.sweep.ReleasedCount += 1
}

func (self *proxyExitSweepMoves) close() {
	for _, s := range self.sessions {
		s.Cancel()
	}
}

// activeProxyClientIds is the set of proxyClientIds whose clients are still
// active: an assignment of any other proxy is released.
func activeProxyClientIds(ctx context.Context, proxyClientIds []server.Id) map[server.Id]bool {
	activeProxies := map[server.Id]bool{}
	if len(proxyClientIds) == 0 {
		return activeProxies
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT client_id FROM network_client WHERE client_id = ANY($1) AND active = true`,
			proxyClientIds,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				server.Raise(result.Scan(&clientId))
				activeProxies[clientId] = true
			}
		})
	})
	return activeProxies
}

// SweepProxyExits is the health pass. It keeps every pending and active exit
// honest:
//   - a removed proxy's exit is released;
//   - a provider with a bad verdict, or an exit whose key now collides, is
//     replaced (auto) or held (manual, strict) at once;
//   - a locked exit that stops passing its exit class, and a strict exit
//     whose address changed, are replaced or held at once;
//   - a provider that went offline, or that the device cannot reach, is marked
//     failing, and replaced or held once the grace has passed;
//   - a recovered provider is cleared;
//   - a provider whose probes report a new key gets it, or is replaced when
//     the new key collides;
//   - an exit a confirm found without a slot (cap) is replaced or held at
//     once.
//
// An idle auto proxy's failed exit is parked rather than replaced
// (UniqueExitSettings.IdleParkAfter): held with no draw, so proxies nobody
// uses take no pins and no searches, and moved when the proxy is used again.
// A strict or manual exit is held as before, idle or not, and a confirmed
// exit that does not fail is never touched.
//
// A held exit is the held lane's (RetryHeldProxyExits). A run walks the
// pending and active assignments as walkProxyExitAssignments describes, up
// to SweepBatchSize, with each page's provider signals read together. Every
// run strips the released rows and the held rows of providers that are gone
// (stripReleasedProxyExits), deletes the released rows past the retention,
// and sets the gauges.
func SweepProxyExits(ctx context.Context, now time.Time, settings *UniqueExitSettings, after *ProxyExitSweepCursor) *ProxyExitSweepResult {
	sweep := &ProxyExitSweepResult{}
	moves := newProxyExitSweepMoves(ctx, settings, sweep)
	defer moves.close()

	// one page: its assignments and the signals read for them
	readPage := func(live []*proxyExitAssignment, pageNow time.Time) func(assignment *proxyExitAssignment, now time.Time) {
		providerIds := []server.Id{}
		proxyIds := []server.Id{}
		seenProviders := map[server.Id]bool{}
		for _, assignment := range live {
			proxyIds = append(proxyIds, assignment.ProxyClientId)
			if !seenProviders[assignment.ProviderClientId] {
				seenProviders[assignment.ProviderClientId] = true
				providerIds = append(providerIds, assignment.ProviderClientId)
			}
		}

		activeProxies := activeProxyClientIds(ctx, proxyIds)
		// each provider's latest probe: its key, and its key under a cutover's
		// other secret, nil without one
		currentKeys := map[server.Id]*struct {
			key        []byte
			altKey     []byte
			observedAt time.Time
		}{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT client_id, egress_key, egress_key_alt, egress_key_observed_at
					FROM provider_egress_location
					WHERE client_id = ANY($1) AND egress_key IS NOT NULL
				`,
				providerIds,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId server.Id
					current := &struct {
						key        []byte
						altKey     []byte
						observedAt time.Time
					}{}
					server.Raise(result.Scan(&clientId, &current.key, &current.altKey, &current.observedAt))
					currentKeys[clientId] = current
				}
			})
		})
		offline := map[server.Id]bool{}
		excluded := map[server.Id]bool{}
		if o, err := uniqueExitProviderOffline(ctx, providerIds, pageNow); err == nil {
			offline = o
		} else {
			glog.Infof("[upe]liveness: %s\n", err)
		}
		if e, err := uniqueExitProviderExcluded(ctx, providerIds); err == nil {
			excluded = e
		} else {
			glog.Infof("[upe]exclusions: %s\n", err)
		}
		configs := loadProxyUniqueExitConfigs(ctx, proxyIds)
		// the residential lock, read once for the page's locked exits. A failed
		// read decides nothing this pass: the locked exits keep their state and
		// the next pass reads again
		lockedProviderIds := []server.Id{}
		for _, assignment := range live {
			if config, ok := configs[assignment.ProxyClientId]; ok && config.ExitClass != "" {
				lockedProviderIds = append(lockedProviderIds, assignment.ProviderClientId)
			}
		}
		var residential map[server.Id]bool
		if 0 < len(lockedProviderIds) {
			if r, err := ResidentialExitClientIds(ctx, lockedProviderIds, pageNow); err == nil {
				residential = r
			} else {
				glog.Infof("[upe]residential: %s\n", err)
			}
		}
		// the page's idle auto proxies, whose failed exits are parked rather
		// than moved (UniqueExitSettings.IdleParkAfter)
		autoProxyIds := []server.Id{}
		for _, assignment := range live {
			if config, ok := configs[assignment.ProxyClientId]; ok && config.ReplaceMode == UniqueExitReplaceAuto {
				autoProxyIds = append(autoProxyIds, assignment.ProxyClientId)
			}
		}
		idleProxies := uniqueExitIdleProxyClientIds(ctx, autoProxyIds, settings, pageNow)

		// now is the assignment's decision time
		return func(assignment *proxyExitAssignment, now time.Time) {
			if !activeProxies[assignment.ProxyClientId] {
				moves.release(assignment, now)
				return
			}
			config, ok := configs[assignment.ProxyClientId]
			if !ok {
				return
			}
			replace := func(reason string) {
				moves.replace(config, assignment, reason, idleProxies[assignment.ProxyClientId], now)
			}

			if excluded[assignment.ProviderClientId] {
				replace(ProxyExitReasonVerdict)
				return
			}
			switch assignment.FailingReason {
			case ProxyExitReasonCollision, ProxyExitReasonExitClass, ProxyExitReasonIpChanged, ProxyExitReasonCap:
				// a confirm saw a new address that collides, that no probe
				// classified for a locked proxy, or that a strict proxy may not
				// take, or confirmed a pin past its hold once its provider was
				// full: no grace
				replace(assignment.FailingReason)
				return
			}
			// a locked exit whose provider no longer passes the lock: its
			// egress or its connection is not residential, or its class is
			// stale
			if config.ExitClass != "" && residential != nil && !residential[assignment.ProviderClientId] {
				replace(ProxyExitReasonExitClass)
				return
			}

			if current, ok := currentKeys[assignment.ProviderClientId]; ok && current.altKey != nil && !bytes.Equal(current.key, assignment.EgressKey) && bytes.Equal(current.altKey, assignment.EgressKey) {
				// the probed address under a cutover's other secret
				// (provider sweep Q5): no address change, so no strict
				// exit is held for it. The exit moves to the probe's key
				updated, collision := updateProxyExitKey(ctx, assignment, current.key)
				if updated {
					sweep.KeyUpdatedCount += 1
				} else if collision {
					replace(ProxyExitReasonCollision)
					return
				}
			} else if current, ok := currentKeys[assignment.ProviderClientId]; ok && !bytes.Equal(current.key, assignment.EgressKey) {
				since := assignment.AssignedAt
				if assignment.ConfirmedAt != nil && since.Before(*assignment.ConfirmedAt) {
					since = *assignment.ConfirmedAt
				}
				if since.Before(current.observedAt) && config.ReplaceMode == UniqueExitReplaceStrict {
					// a strict exit keeps the address it was pinned to: a probe
					// that saw another holds it
					replace(ProxyExitReasonIpChanged)
					return
				}
				if since.Before(current.observedAt) {
					updated, collision := updateProxyExitKey(ctx, assignment, current.key)
					if updated {
						sweep.KeyUpdatedCount += 1
					} else if collision {
						replace(ProxyExitReasonCollision)
						return
					}
				}
			}

			failing := offline[assignment.ProviderClientId] || assignment.FailingReason == ProxyExitReasonUnreachable
			switch {
			case failing && assignment.FailingSince == nil:
				reason := ProxyExitReasonOffline
				if !offline[assignment.ProviderClientId] {
					reason = assignment.FailingReason
				}
				ReportProxyExitFailing(ctx, assignment.ProxyClientId, assignment.AssignmentId, reason, now)
				sweep.MarkedFailingCount += 1
			case failing && settings.ReplacementGrace <= now.Sub(*assignment.FailingSince):
				reason := assignment.FailingReason
				if reason == "" {
					reason = ProxyExitReasonOffline
				}
				replace(reason)
			case !failing && assignment.FailingReason == ProxyExitReasonOffline:
				clearProxyExitFailing(ctx, assignment)
				sweep.ClearedCount += 1
			}
		}
	}

	endNow := walkProxyExitAssignments(ctx, now, settings, after, proxyExitSweepHealthStatesSql, settings.SweepBatchSize, sweep, readPage)

	sweep.StrippedCount, sweep.ScrubbedCount = stripReleasedProxyExits(ctx)

	server.Db(ctx, func(conn server.PgConn) {
		tag := server.RaisePgResult(conn.Exec(
			ctx,
			`
				DELETE FROM proxy_exit_assignment
				WHERE assignment_id IN (
					SELECT assignment_id
					FROM proxy_exit_assignment
					WHERE state = 'released' AND released_at < $1
					LIMIT 5000
				)
			`,
			endNow.UTC().Add(-settings.ReleasedRetention),
		))
		sweep.DeletedCount = int(tag.RowsAffected())
	})

	// a run walks part of the assignments, so the gauges count all of them
	stateCounts := map[string]int{
		proxyExitAssignmentPending:   0,
		proxyExitAssignmentActive:    0,
		proxyExitAssignmentReplacing: 0,
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT state, count(*)
				FROM proxy_exit_assignment
				WHERE state IN ('pending', 'active', 'replacing')
				GROUP BY state
			`,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var state string
				var count int
				server.Raise(result.Scan(&state, &count))
				stateCounts[state] = count
			}
		})
	})
	for state, count := range stateCounts {
		sweep.LiveCount += count
		proxyUniqueExitAssignments.WithLabelValues(state).Set(float64(count))
	}
	proxyUniqueExitSweepSnapshot.Set(float64(server.NowUtc().Unix()))
	if last := uniqueExitSupplyGaugeAt.Load(); last == 0 || settings.SupplyGaugeInterval <= endNow.Sub(time.Unix(0, last)) {
		uniqueExitSupplyGaugeAt.Store(endNow.UnixNano())
		setUniqueExitSupplyGauge(ctx, endNow, settings)
	}
	return sweep
}

// The most rows one run strips of each kind: the rows released, or whose
// provider went, since the last run, which are far fewer.
const proxyExitStripBatchSize = 5000

// stripReleasedProxyExits keeps of each released assignment only its account,
// device, provider, times and reasons: its exit's key, its place, its
// throughput and its last confirm go. It strips a released row at the sweep
// after its release, never at the release, as a replacement that finds every
// candidate taken puts its exit back in the release's own transaction, key and
// all. And a held exit whose provider is gone, as a client removed or an
// account deleted, keeps its hold but loses its key: no check can match it
// again, and a strict exit stays held until the customer rotates it (owner
// decision, 2026-12-12: "25 h, key and place gone").
func stripReleasedProxyExits(ctx context.Context) (stripped int, scrubbed int) {
	server.Db(ctx, func(conn server.PgConn) {
		tag := server.RaisePgResult(conn.Exec(
			ctx,
			`
				UPDATE proxy_exit_assignment
				SET
					egress_key = ''::bytea,
					location_id = NULL,
					country_code = '',
					estimated_bytes_per_second = 0,
					confirmed_at = NULL
				WHERE assignment_id IN (
					SELECT assignment_id
					FROM proxy_exit_assignment
					WHERE
						state = 'released' AND
						released_at IS NOT NULL AND
						(
							octet_length(egress_key) <> 0 OR
							location_id IS NOT NULL OR
							country_code <> '' OR
							estimated_bytes_per_second <> 0 OR
							confirmed_at IS NOT NULL
						)
					LIMIT $1
				) AND state = 'released'
			`,
			proxyExitStripBatchSize,
		))
		stripped = int(tag.RowsAffected())
	})
	server.Db(ctx, func(conn server.PgConn) {
		tag := server.RaisePgResult(conn.Exec(
			ctx,
			`
				UPDATE proxy_exit_assignment
				SET egress_key = ''::bytea
				WHERE assignment_id IN (
					SELECT held.assignment_id
					FROM proxy_exit_assignment held
					WHERE
						held.state = 'replacing' AND
						octet_length(held.egress_key) <> 0 AND
						NOT EXISTS (
							SELECT 1 FROM network_client
							WHERE
								network_client.client_id = held.provider_client_id AND
								network_client.active
						)
					LIMIT $1
				) AND state = 'replacing'
			`,
			proxyExitStripBatchSize,
		))
		scrubbed = int(tag.RowsAffected())
	})
	return
}

// RetryHeldProxyExits is the held lane. It walks the held exits (replacing):
//   - a removed proxy's held exit is released;
//   - a held auto proxy whose exit's provider is back goes back to that exit at
//     the run that first reads a probe taken after the exit failed
//     (proxyExitProbe), if nothing holds the exit any more, its provider has a
//     free slot and no other of the network's proxies holds the address. It
//     takes no search, no wait and none of the caps, which count replacements.
//     A loaded device usually returns its exit before that, at its own check
//     (ConfirmProxyExitKeys). Until 2026-12-22 neither did: the search leaves
//     out the exit's provider, so where a location had no other exit free the
//     proxy stayed held, with its working exit reported as no supply;
//   - otherwise a held auto proxy is searched for again once its wait is over
//     (uniqueExitHeldRetryWait), and moved, or held again with the reason the
//     customer sees; an idle one is parked instead, with no search and no
//     return (UniqueExitSettings.IdleParkAfter);
//   - a parked proxy stays parked while it is idle, and is moved to a new
//     exit as soon as it is in use again, without the caps: its device asks
//     for one as it loads (AllocateParkedProxyExit), and this is for a device
//     that cannot, such as one of a proxy release before parking;
//   - a manual or strict proxy keeps its held exit: only rotate-exit, or a
//     strict exit's own confirm, ends the hold.
//
// A run walks the held assignments as walkProxyExitAssignments describes, up
// to HeldSweepBatchSize. Each retry is a replacement search, so the lane's
// runs are its searches' time; the health pass does not wait on them. A
// parked proxy costs one indexed read of its page, and the held proxies in use
// share one more, of their providers' probes.
func RetryHeldProxyExits(ctx context.Context, now time.Time, settings *UniqueExitSettings, after *ProxyExitSweepCursor) *ProxyExitSweepResult {
	sweep := &ProxyExitSweepResult{}
	moves := newProxyExitSweepMoves(ctx, settings, sweep)
	defer moves.close()

	readPage := func(live []*proxyExitAssignment, pageNow time.Time) func(assignment *proxyExitAssignment, now time.Time) {
		proxyIds := []server.Id{}
		for _, assignment := range live {
			proxyIds = append(proxyIds, assignment.ProxyClientId)
		}
		activeProxies := activeProxyClientIds(ctx, proxyIds)
		configs := loadProxyUniqueExitConfigs(ctx, proxyIds)
		autoProxyIds := []server.Id{}
		for _, proxyId := range proxyIds {
			if config, ok := configs[proxyId]; ok && config.ReplaceMode == UniqueExitReplaceAuto {
				autoProxyIds = append(autoProxyIds, proxyId)
			}
		}
		idleProxies := uniqueExitIdleProxyClientIds(ctx, autoProxyIds, settings, pageNow)
		// the probes of the providers whose held exit a proxy in use waits on
		returnProviderIds := []server.Id{}
		for _, assignment := range live {
			config, ok := configs[assignment.ProxyClientId]
			if ok && config.ReplaceMode == UniqueExitReplaceAuto && config.State != proxyUniqueExitStateParked && !idleProxies[assignment.ProxyClientId] {
				returnProviderIds = append(returnProviderIds, assignment.ProviderClientId)
			}
		}
		probes := loadProxyExitProbes(ctx, returnProviderIds, pageNow.Add(-settings.EgressKeyMaxAge))

		// now is the assignment's decision time
		return func(assignment *proxyExitAssignment, now time.Time) {
			if !activeProxies[assignment.ProxyClientId] {
				moves.release(assignment, now)
				return
			}
			config, ok := configs[assignment.ProxyClientId]
			if !ok || config.ReplaceMode != UniqueExitReplaceAuto {
				return
			}
			idle := idleProxies[assignment.ProxyClientId]
			if config.State == proxyUniqueExitStateParked {
				if idle {
					sweep.ParkedIdleCount += 1
				} else {
					moves.unpark(config, assignment, now)
				}
				return
			}
			if probe := probes[assignment.ProviderClientId]; !idle && probe != nil && probe.returns(assignment) &&
				reactivateHeldProxyExit(ctx, assignment, config.ExitClass, probe.keys, false, now) {
				sweep.ReturnedCount += 1
				return
			}
			if now.Sub(config.UpdateTime) < uniqueExitHeldRetryWait(config, assignment, settings) {
				// held recently: the caps rarely change within a few passes,
				// and a search that found nothing backs off
				sweep.HeldWaitingCount += 1
				return
			}
			reason := assignment.FailingReason
			if reason == "" {
				reason = ProxyExitReasonOffline
			}
			moves.replace(config, assignment, reason, idle, now)
		}
	}

	walkProxyExitAssignments(ctx, now, settings, after, proxyExitSweepHeldStatesSql, settings.HeldSweepBatchSize, sweep, readPage)
	return sweep
}

// updateProxyExitKey moves an exit to its provider's new key. It reports a
// collision when another of the network's live exits holds the key, and
// neither when another writer holds the key's lock right now (the next pass
// decides).
func updateProxyExitKey(ctx context.Context, assignment *proxyExitAssignment, key []byte) (updated bool, collision bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		if !tryLockUniqueExitKeyInTx(ctx, tx, assignment.NetworkId, key) {
			return
		}
		var taken bool
		server.Raise(tx.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1
					FROM proxy_exit_assignment
					WHERE
						network_id = $1 AND
						egress_key = $2 AND
						state IN ('pending', 'active') AND
						assignment_id <> $3
				)
			`,
			assignment.NetworkId,
			key,
			assignment.AssignmentId,
		).Scan(&taken))
		if taken {
			collision = true
			return
		}
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE proxy_exit_assignment
				SET egress_key = $2
				WHERE assignment_id = $1 AND state IN ('pending', 'active')
			`,
			assignment.AssignmentId,
			key,
		))
		updated = tag.RowsAffected() == 1
	})
	return
}

// Reports whether another live exit of the network holds key. The caller holds
// the key's (network, key) lock (tryLockUniqueExitKeyInTx).
func proxyExitKeyTakenInTx(ctx context.Context, tx server.PgTx, networkId server.Id, key []byte, assignmentId server.Id) (taken bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1
				FROM proxy_exit_assignment
				WHERE
					network_id = $1 AND
					egress_key = $2 AND
					state IN ('pending', 'active') AND
					assignment_id <> $3
			)
		`,
		networkId,
		key,
		assignmentId,
	).Scan(&taken))
	return
}

func clearProxyExitFailing(ctx context.Context, assignment *proxyExitAssignment) {
	server.Db(ctx, func(conn server.PgConn) {
		server.RaisePgResult(conn.Exec(
			ctx,
			`
				UPDATE proxy_exit_assignment
				SET failing_since = NULL, failing_reason = ''
				WHERE
					assignment_id = $1 AND
					failing_reason = 'offline' AND
					state IN ('pending', 'active')
			`,
			assignment.AssignmentId,
		))
	})
}

func setUniqueExitSupplyGauge(ctx context.Context, now time.Time, settings *UniqueExitSettings) {
	server.HandleError(func() {
		counts := map[string]int{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT country_code, count(DISTINCT egress_key)
					FROM provider_egress_location
					WHERE
						egress_key IS NOT NULL AND
						$1 <= egress_key_observed_at
					GROUP BY country_code
				`,
				now.UTC().Add(-settings.EgressKeyMaxAge),
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var countryCode string
					var count int
					server.Raise(result.Scan(&countryCode, &count))
					counts[countryCode] = count
				}
			})
		})
		proxyUniqueExitSupplyKeys.Reset()
		for countryCode, count := range counts {
			proxyUniqueExitSupplyKeys.WithLabelValues(countryCode).Set(float64(count))
		}
		proxyUniqueExitSupplySnapshot.Set(float64(server.NowUtc().Unix()))
	})
	// the residential lock's supply by class and region, and what of it a
	// locked draw could take now (proxy_exit_class_supply.go), each with its
	// own snapshot: a failed read of one leaves the others' values and times
	// as they were
	setUniqueExitSupplyClassGauge(ctx, now, settings)
	setUniqueExitResidentialUsableGauge(ctx, now, settings)
}
