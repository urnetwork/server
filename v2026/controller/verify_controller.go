package controller

// verify_controller.go — the `/verify` routing-verification protocol
// (sn/VALIDATOR.md §§2-9): SEED and EXTEND per the §4.1/§4.2 checklists, the
// four Ed25519 signatures over the canonical messages of Appendix A (built
// and verified via package connect so server and validator can never disagree
// on bytes), poisoning per §9, idempotent retries per §4.3, and proof
// assembly/publication per §3.3/§6.2.
//
// Authentication is the protocol's own signatures, not a JWT (PLAN.md D-7):
// the SEED body carries the validator's client_id and the server checks the
// submitted vpk equals that client's registered Ed25519 key
// (model.GetClientPublicKey). The hop identity is never asserted by the
// caller — it is derived from the request source ip via the egress index
// (§8.1).
//
// Poisoning (§9): a SEED whose source ip does not resolve to a provider, or
// whose caller is unknown/ineligible/softly-over-limit, still creates a
// normal-looking trail with valid ASSIGNs, carried all the way to depth M
// with server-stamped times, then a normal-looking signed proof — but the
// trail is never written to `verify_trail`. Its pending hops are selected
// from the same eligible, routable provider set as a real trail (a shadow
// route), but no provider statistics are changed; pad writes keep response
// timing close. A synthetic id is used only for an already-confirmed,
// unresolved seed or when the routable population is empty.
// Only past the hard rate limits (the DoS bound on state creation) is a
// request refused outright.
//
// Retry on the other family (§8.2, IPV6.md C7): the first attempts of a step
// whose source the step cannot attribute are answered
// `421 source-egress-unresolved` with nothing changed, so the validator can
// resend through the provider's other family: a registered validator's SEED
// whose source resolves to no provider, and a valid EXTEND whose source
// resolves to no provider or to another than the pending one. Past
// VerifyUnattributedAttemptLimit the seed is poisoned and the EXTEND fails.
// Any other SEED gets the answer it always got, so the 421 tells only a
// registered key whether its source is attributed (§9).

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// VerifyServerKey is one server Ed25519 signing key, addressed by the 1-byte
// `server_key_id` carried in every ASSIGN/FINAL message (§3.5).
type VerifyServerKey struct {
	ServerKeyId byte
	PrivateKey  ed25519.PrivateKey
}

// verifyServerKeysFromVault loads the signing keys from the `verify.yml`
// vault resource (peer of `jwt.yml`):
//
//	keys:
//	  - server_key_id: 0
//	    seed: <base64 std 32-byte ed25519 seed>
//
// The first entry signs new trails; all entries are published via
// `GET /verify/keys` so historical proofs verify across rotations.
var verifyServerKeysFromVault = sync.OnceValue(func() []*VerifyServerKey {
	res := server.ScopedVault.RequireSimpleResource("verify.yml")
	var conf struct {
		Keys []struct {
			ServerKeyId int    `yaml:"server_key_id"`
			Seed        string `yaml:"seed"`
		} `yaml:"keys"`
	}
	res.UnmarshalYaml(&conf)
	keys := []*VerifyServerKey{}
	seenIds := map[int]bool{}
	for _, confKey := range conf.Keys {
		if confKey.ServerKeyId < 0 || 255 < confKey.ServerKeyId {
			panic(fmt.Errorf("verify.yml server_key_id out of range: %d", confKey.ServerKeyId))
		}
		if seenIds[confKey.ServerKeyId] {
			panic(fmt.Errorf("verify.yml reuses server_key_id %d", confKey.ServerKeyId))
		}
		seenIds[confKey.ServerKeyId] = true
		seed, err := base64.StdEncoding.DecodeString(confKey.Seed)
		if err != nil {
			panic(fmt.Errorf("verify.yml bad key seed: %s", err))
		}
		if len(seed) != ed25519.SeedSize {
			panic(fmt.Errorf("verify.yml key seed must be %d bytes: %d", ed25519.SeedSize, len(seed)))
		}
		keys = append(keys, &VerifyServerKey{
			ServerKeyId: byte(confKey.ServerKeyId),
			PrivateKey:  ed25519.NewKeyFromSeed(seed),
		})
	}
	if len(keys) == 0 {
		panic(fmt.Errorf("verify.yml must define at least one key"))
	}
	return keys
})

// verifyServerKeysInstance, when set, overrides the vault keys (the
// swappable-instance pattern of `SetCoinbaseClient`, for tests).
var verifyServerKeysInstance []*VerifyServerKey

func SetVerifyServerKeys(keys []*VerifyServerKey) {
	verifyServerKeysInstance = keys
}

func verifyServerKeys() []*VerifyServerKey {
	if verifyServerKeysInstance != nil {
		return verifyServerKeysInstance
	}
	return verifyServerKeysFromVault()
}

// verifySigningKey is the newest key (first entry), which signs new trails.
func verifySigningKey() *VerifyServerKey {
	return verifyServerKeys()[0]
}

// verifySyntheticSeedContext domain-separates the synthetic-seed-id HMAC from
// any other use of the server signing seed.
const verifySyntheticSeedContext = "urnetwork/verify/synthetic-seed/v1"

// verifySyntheticSeedId derives a deterministic synthetic seed-hop id from a
// source `anchor`, so an unresolved-source poison seed returns a STABLE
// `trail[0]` across identical repeated seeds (§9, V2). Before this the poison
// seed used a fresh `server.NewId()` per call, so a caller could seed twice and
// compare `trail[0]` — changes → poison, stable → real — a cheap oracle. A
// deterministic id per source mimics how a real source resolves to one stable
// provider id.
//
// The anchor is the caller's canonical (port-stripped) source ip, NOT the raw
// `ClientAddress`: nginx forces `X-UR-Forwarded-For = $remote_addr:$remote_port`
// (V11), so the ephemeral source port varies per connection and anchoring on it
// would reopen the oracle. `ResolveVerifyEgress` keys on the ip alone, so the
// synthetic id must too.
//
// The HMAC secret is the server signing seed (verify.yml), so the id is stable
// across a deployment but unguessable — an outside observer can neither
// precompute a source's synthetic id nor invert one back to a source ip.
func verifySyntheticSeedId(anchor string) server.Id {
	mac := hmac.New(sha256.New, verifySigningKey().PrivateKey.Seed())
	mac.Write([]byte(verifySyntheticSeedContext))
	mac.Write([]byte(anchor))
	sum := mac.Sum(nil)
	var id server.Id
	copy(id[:], sum[:16])
	return id
}

// verifySyntheticEgressContext domain-separates the synthetic egress-IP-hash
// HMAC from verifySyntheticSeedId and every other use of the signing seed.
const verifySyntheticEgressContext = "urnetwork/verify/synthetic-egress/v1"

// verifySyntheticEgressIpHash derives a deterministic synthetic egress-IP-hash
// for a poison seed hop (D27, §9 indistinguishability): a poison hop must carry
// a synthetic, deterministic egress-IP-hash — shaped like a real one (32 bytes)
// and STABLE per source (the verifySyntheticSeedId V2 treatment) — so poison
// and real proofs are shaped identically and there is no observable branch on
// poison for this field. Keyed on the server signing seed so it is unguessable
// and never collides with a real provider's peppered egress-IP-hash.
func verifySyntheticEgressIpHash(anchor string) [32]byte {
	mac := hmac.New(sha256.New, verifySigningKey().PrivateKey.Seed())
	mac.Write([]byte(verifySyntheticEgressContext))
	mac.Write([]byte(anchor))
	return [32]byte(mac.Sum(nil))
}

// verifyServerKeyById selects the key a trail was started under, so a trail
// keeps one `server_key_id` across a rotation. Falls back to the newest key
// if the id is unknown (removed from the vault mid-trail).
func verifyServerKeyById(serverKeyId byte) *VerifyServerKey {
	for _, key := range verifyServerKeys() {
		if key.ServerKeyId == serverKeyId {
			return key
		}
	}
	return verifySigningKey()
}

// verifySettingsInstance holds the protocol parameters (§5.5). Swappable for
// tests via `SetVerifySettings`.
var verifySettingsInstance *model.VerifySettings

// Test-only scheduling hook immediately before an EXTEND takes its trail
// mutation lock. Production leaves it nil; controller tests use it to force a
// stale-read ordering without sleeps or scheduler luck.
var verifyExtendBeforeTrailLock func()

var verifySettingsFromVault = sync.OnceValue(func() *model.VerifySettings {
	return parseVerifySettings(server.ScopedVault.RequireSimpleResource("verify.yml"))
})

// parseVerifySettings is the verify.yml settings loader, kept apart from the
// process-wide once so its rules can be exercised directly.
func parseVerifySettings(res *server.SimpleResource) *model.VerifySettings {
	var conf struct {
		Profile       string `yaml:"profile"`
		PolicyHash    string `yaml:"policy_hash"`
		EgressHashKey string `yaml:"egress_hash_key"`
		Settings      struct {
			StepTimeoutSeconds           int64  `yaml:"step_timeout_seconds"`
			StepTimeoutGraceSeconds      int64  `yaml:"step_timeout_grace_seconds"`
			TrailTtlGraceSeconds         int64  `yaml:"trail_ttl_grace_seconds"`
			EgressTtlSeconds             int64  `yaml:"egress_ttl_seconds"`
			EgressRefreshSeconds         int64  `yaml:"egress_refresh_seconds"`
			ReliabilityAMin              int64  `yaml:"reliability_a_min"`
			StatsPeriodSeconds           int64  `yaml:"stats_period_seconds"`
			EgressIpv4Prefix             int    `yaml:"egress_ipv4_prefix"`
			EgressIpv6Prefix             int    `yaml:"egress_ipv6_prefix"`
			EgressHashKeyId              string `yaml:"egress_hash_key_id"`
			SoftGuardrailsEnabled        bool   `yaml:"soft_guardrails_enabled"`
			HardSeedPerMinutePerSource   int64  `yaml:"hard_seed_per_minute_per_source"`
			HardExtendPerMinutePerSource int64  `yaml:"hard_extend_per_minute_per_source"`
			HardActiveTrailsPerSource    int64  `yaml:"hard_active_trails_per_source"`
			// server-only keys, absent from the policy's verify section
			CohortSize                      *int `yaml:"cohort_size"`
			CohortLifetimeLimit             *int `yaml:"cohort_lifetime_limit"`
			HopLatencyFromAttributedAttempt bool `yaml:"hop_latency_from_attributed_attempt"`
			// the per-epoch egress keys (model/verify_egress_epoch_key_model.go,
			// provider sweep Q5): the settlement epoch the subnet's
			// egress hash scheme amendment takes effect, and the scheme's id.
			// Absent: the static egress_hash_key keys every window
			EgressEpochKeysFromEpoch *uint64 `yaml:"egress_epoch_keys_from_epoch"`
			EgressEpochKeySchemeId   string  `yaml:"egress_epoch_key_scheme_id"`
		} `yaml:"settings"`
	}
	res.UnmarshalYaml(&conf)
	if conf.Profile != "testnet" && conf.Profile != "mainnet" {
		panic(fmt.Errorf("verify.yml profile must be testnet or mainnet"))
	}
	if cfg := stConfig(); cfg != nil {
		if cfg.Profile != conf.Profile || !strings.EqualFold(conf.PolicyHash, fmt.Sprintf("0x%x", cfg.PolicyHash)) {
			panic(fmt.Errorf("verify.yml profile/policy_hash does not match st.yml"))
		}
	}
	v := conf.Settings
	if v.EgressEpochKeysFromEpoch != nil && v.EgressEpochKeySchemeId == "" {
		panic(fmt.Errorf("verify.yml egress_epoch_keys_from_epoch needs egress_epoch_key_scheme_id"))
	}
	// once windows have their own keys the static key may be deleted
	// (provider sweep Q5): nothing hashes under it after the switch
	var key []byte
	var err error
	if conf.EgressHashKey != "" || v.EgressEpochKeysFromEpoch == nil {
		key, err = base64.StdEncoding.DecodeString(conf.EgressHashKey)
		if err != nil || len(key) != 32 {
			panic(fmt.Errorf("verify.yml egress_hash_key must be base64 32 bytes"))
		}
	}
	s := model.DefaultVerifySettings()
	if v.StepTimeoutSeconds <= 0 || v.StepTimeoutGraceSeconds < 0 || v.TrailTtlGraceSeconds <= 0 ||
		v.EgressTtlSeconds <= 0 || v.EgressRefreshSeconds <= 0 || v.StatsPeriodSeconds <= 0 || v.ReliabilityAMin <= 0 ||
		v.EgressIpv4Prefix < 0 || v.EgressIpv4Prefix > 32 || v.EgressIpv6Prefix < 0 || v.EgressIpv6Prefix > 128 ||
		v.EgressHashKeyId == "" || v.HardSeedPerMinutePerSource <= 0 || v.HardExtendPerMinutePerSource <= 0 || v.HardActiveTrailsPerSource <= 0 {
		panic(fmt.Errorf("verify.yml settings are incomplete or invalid"))
	}
	s.StepTimeout = time.Duration(v.StepTimeoutSeconds) * time.Second
	s.StepTimeoutGrace = time.Duration(v.StepTimeoutGraceSeconds) * time.Second
	s.TrailLockTtl = s.StepTimeout + s.StepTimeoutGrace
	s.TrailTtlGrace = time.Duration(v.TrailTtlGraceSeconds) * time.Second
	s.EgressTtl = time.Duration(v.EgressTtlSeconds) * time.Second
	s.EgressRefreshInterval = time.Duration(v.EgressRefreshSeconds) * time.Second
	s.StatsPeriod = time.Duration(v.StatsPeriodSeconds) * time.Second
	s.ReliabilityAMin = v.ReliabilityAMin
	s.EgressHashV4Prefix, s.EgressHashV6Prefix = v.EgressIpv4Prefix, v.EgressIpv6Prefix
	s.EgressHashKey, s.EgressHashKeyId = append([]byte(nil), key...), v.EgressHashKeyId
	if v.EgressEpochKeysFromEpoch != nil {
		from := *v.EgressEpochKeysFromEpoch
		s.EgressEpochKeysFromEpoch, s.EgressEpochKeySchemeId = &from, v.EgressEpochKeySchemeId
		glog.Infof("[verify]egress keys per window from settlement epoch %d, scheme %s\n", from, v.EgressEpochKeySchemeId)
	}
	s.SoftLimitsEnabled = v.SoftGuardrailsEnabled
	s.HopLatencyFromAttributedAttempt = v.HopLatencyFromAttributedAttempt
	s.SeedRateHardLimit, s.ExtendRateHardLimit, s.ActiveTrailsHardLimit = v.HardSeedPerMinutePerSource, v.HardExtendPerMinutePerSource, v.HardActiveTrailsPerSource
	if s.CohortSize, s.CohortLifetimeLimit, err = verifyCohortSettings(conf.Profile, v.CohortSize, v.CohortLifetimeLimit); err != nil {
		panic(fmt.Errorf("verify.yml %w", err))
	}
	if 0 < s.CohortSize {
		s.CohortCensusLimit = verifyCohortCensusLimit(s.CohortLifetimeLimit)
	}
	if cfg := stConfig(); cfg != nil {
		// The cohort's settlement epoch is this deployment's st epoch mirror.
		// Without one the cohort admits nobody; it never samples unbounded.
		s.CohortDeploymentKey = cfg.DeploymentKey()
	}
	if 0 < s.CohortSize {
		glog.Infof("[verify]next-hop cohort %d per settlement epoch, %d lifetime, deployment %q\n", s.CohortSize, s.CohortLifetimeLimit, s.CohortDeploymentKey)
	}
	return s
}

// The SN25 validator fails hard once its provider census passes the signed
// max_providers (4096 at launch). It never expires a quality score, so its
// census is every provider the lineage has ever scored, which the lifetime
// limit bounds (the per-epoch size cannot). 2000 keeps the census under half
// of 4096: a lost lifetime set (Redis data loss) can re-admit at most another
// 2000 before the validator reaches its bound. A settlement transition costs
// about 414 bytes a provider (one egress hash), about 0.83 MB for 2000,
// against its 2 MiB cap.
//
// The validator seeds at most 30 trails a minute (3/4 of the 40/min hard
// limit), each with M-1 = 7 assignments: about 15,000 assignments in a
// 360-block native epoch. A 1500 cohort needs 1500 x a_min 8 = 12,000 to put
// every member past a_min, so it does within one native epoch at full pace,
// and it leaves 500 lifetime slots to replace members that leave.
const (
	verifyDefaultCohortSize          = 1500
	verifyDefaultCohortLifetimeLimit = 2000
)

// verifyValidatorMaxProviders is the SN25 validator's signed provider census
// bound, max_providers, 4,096 at launch (sn VERSION2.md:32,219). It is a
// fixed dimension of the validator's production capacity: no capacity
// revision may change it (sn validator/config_evidence_v2.go:35,
// validator/production_capacity.go:85-94). The validator unions this
// settlement window, every provider it ever scored and this tempo's egress
// providers into one census and fails the measurement and the settlement past
// the bound (validator/measurement_stats_v2.go:36-73,
// validator/attempt_settlement_v2_runtime.go:225-262). Its quality EMAs are
// never evicted, only the window and the egress sets rotate
// (validator/stats.go:481-501,315-332), and only server-assigned hops are
// scored; its own seed hop is never measured (validator/trail_seed_pool.go:5-7).
// So every provider the server ever admits must fit in it.
const verifyValidatorMaxProviders = 4096

// With stale rotation (model/verify_cohort_rotation.go) the lifetime set is
// the active set, and the census, every provider ever admitted, is bounded
// separately: unclaimed providers still never grow it past the lifetime
// limit, and claimed fleets' members may grow it to three quarters of the
// validator's 4,096, leaving 1,024 for anything the validator lineage scored
// outside the cohort. The census is durable in Postgres, so a Redis data loss
// refuses new providers until it is restored instead of re-admitting up to
// another lifetime limit, which is what kept the limit under half of 4,096.
// The settlement transition, about 414 bytes per scored provider, stays near
// 1.3 MB at 3,072 against max_transition_bytes 2 MiB (sn VERSION2.md:33). The
// per-epoch window and the per-tempo egress hashes follow the cohort size,
// which rotation does not change.
//
// In the rolling census (sn VERIFY-COHORT-V2.md, model/verify_cohort_rolling.go)
// this limit no longer applies: the validator retires idle members' quality, the
// census counts a member only until the validator has folded two windows after
// its last assignment, and the lifetime limit (2,000) bounds every tier, claimed
// members ahead of the rest through headroom. The validator then holds at most
// two windows' members, each counted under 2,000 when admitted, so under 4,096.
const verifyDefaultCohortCensusLimit = 3072

// The census limit for a lifetime limit: never below it, so rotation can only
// add room, and never above the validator's census, which verifyCohortSettings
// guarantees by refusing a larger lifetime limit.
func verifyCohortCensusLimit(lifetimeLimit int) int {
	return min(max(lifetimeLimit, verifyDefaultCohortCensusLimit), verifyValidatorMaxProviders)
}

// verifyCohortSettings resolves the verify.yml cohort keys. Mainnet always
// bounds next-hop sampling: absent keys take the defaults and zero is refused.
// Testnet keeps unbounded sampling unless a key is present. One key given
// alone derives the other so the lifetime limit never undercuts the size.
func verifyCohortSettings(profile string, size, lifetimeLimit *int) (int, int, error) {
	if size == nil && lifetimeLimit == nil {
		if profile == "mainnet" {
			return verifyDefaultCohortSize, verifyDefaultCohortLifetimeLimit, nil
		}
		return 0, 0, nil
	}
	var resolvedSize, resolvedLimit int
	switch {
	case size != nil && lifetimeLimit != nil:
		resolvedSize, resolvedLimit = *size, *lifetimeLimit
	case size != nil:
		resolvedSize, resolvedLimit = *size, max(*size, verifyDefaultCohortLifetimeLimit)
	default:
		resolvedSize, resolvedLimit = min(verifyDefaultCohortSize, *lifetimeLimit), *lifetimeLimit
	}
	if resolvedSize <= 0 || resolvedLimit < resolvedSize {
		return 0, 0, fmt.Errorf("cohort_size must be positive and at most cohort_lifetime_limit")
	}
	// every admitted provider stays in the validator's census
	if verifyValidatorMaxProviders < resolvedLimit {
		return 0, 0, fmt.Errorf("cohort_lifetime_limit must be at most %d, the validator's max_providers", verifyValidatorMaxProviders)
	}
	return resolvedSize, resolvedLimit, nil
}

func SetVerifySettings(settings *model.VerifySettings) {
	verifySettingsInstance = settings
}

// VerifySettings returns the canonical verify-protocol settings for this
// process. API request handling and Connect's observed-egress feeder run in
// separate binaries, but they must load the same verify.yml profile: in
// particular, EgressHashKey defines the private Redis index namespace shared
// by the writer and reader.
func VerifySettings() *model.VerifySettings {
	if verifySettingsInstance != nil {
		return verifySettingsInstance
	}
	return verifySettingsFromVault()
}

func verifySettings() *model.VerifySettings {
	return VerifySettings()
}

// VerifyArgs is the decoded `POST /verify` body — the superset of the two
// wire shapes `connect.VerifySeedArgs` and `connect.VerifyExtendArgs`.
// `TrailId` presence dispatches: nil → SEED, non-nil → EXTEND.
type VerifyArgs struct {
	ClientId server.Id `json:"client_id"`
	// seed shape (§4.1)
	Vpk         []byte `json:"vpk"`
	ClientNonce []byte `json:"client_nonce"`
	SeedSig     []byte `json:"seed_sig"`
	M           int    `json:"M"`
	// extend shape (§4.2)
	TrailId   *server.Id  `json:"trail_id"`
	Trail     []server.Id `json:"trail"`
	ExtendSig []byte      `json:"extend_sig"`
}

// Verify backs `POST /verify`. The result is one of the two connect wire
// shapes: `*connect.VerifyAssignResult` (non-final) or
// `*connect.VerifyFinalResult` (depth M).
func Verify(
	verify *VerifyArgs,
	clientSession *session.ClientSession,
) (any, error) {
	if verify.TrailId == nil {
		return verifySeed(verify, clientSession)
	}
	return verifyExtend(verify, clientSession)
}

// verifyClampM clamps a requested trail depth into [MMin, MMax]; a missing M
// takes the default (§5.5).
func verifyClampM(m int) int {
	if m == 0 {
		return connect.VerifyMDefault
	}
	if m < connect.VerifyMMin {
		return connect.VerifyMMin
	}
	if connect.VerifyMMax < m {
		return connect.VerifyMMax
	}
	return m
}

// verifyConnectIds converts hop ids to the wire id type for the canonical
// message builders.
func verifyConnectIds(clientIds []server.Id) []connect.Id {
	connectIds := make([]connect.Id, len(clientIds))
	for i, clientId := range clientIds {
		connectIds[i] = connect.Id(clientId)
	}
	return connectIds
}

// verifyConfirmedIds returns the trail's confirmed hop ids in order (seed
// first).
func verifyConfirmedIds(trail *model.VerifyTrail) []server.Id {
	clientIds := make([]server.Id, len(trail.Hops))
	for i, hop := range trail.Hops {
		clientIds[i] = hop.ClientId
	}
	return clientIds
}

// verifyCachedResponse is the `{vtr_<trailId>}resp` envelope for idempotent
// retries (§4.3): exactly one of the two response shapes.
type verifyCachedResponse struct {
	Assign *connect.VerifyAssignResult `json:"assign,omitempty"`
	Final  *connect.VerifyFinalResult  `json:"final,omitempty"`
}

func verifyEncodeCachedResponse(cached *verifyCachedResponse) string {
	cachedJson, err := json.Marshal(cached)
	server.Raise(err)
	return string(cachedJson)
}

func verifyDecodeCachedResponse(responseJson string) (any, error) {
	var cached verifyCachedResponse
	err := json.Unmarshal([]byte(responseJson), &cached)
	if err != nil {
		return nil, err
	}
	if cached.Final != nil {
		return cached.Final, nil
	}
	if cached.Assign != nil {
		return cached.Assign, nil
	}
	return nil, fmt.Errorf("empty cached response")
}

// verifySeed implements the §4.1 SEED checklist. The checks are evaluated in
// full before branching so real and poisoned seeds share one code path and
// one response shape.
func verifySeed(
	verify *VerifyArgs,
	clientSession *session.ClientSession,
) (any, error) {
	return verifySeedWithAdmission(verify, clientSession, nil)
}

// The optional private observer stops deterministic admission tests before
// configuration or mutable state. Production uses the same checks with nil.
func verifySeedWithAdmission(
	verify *VerifyArgs,
	clientSession *session.ClientSession,
	beforeState func() error,
) (any, error) {
	ctx := clientSession.Ctx

	// input shape (a caller that cannot even form the message gets a plain
	// error — signature validity does not depend on any provider state, so
	// this is not an oracle)
	if len(verify.Vpk) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("400 vpk must be %d bytes", ed25519.PublicKeySize)
	}
	if len(verify.ClientNonce) != connect.VerifyNonceSize {
		return nil, fmt.Errorf("400 client_nonce must be %d bytes", connect.VerifyNonceSize)
	}
	if len(verify.SeedSig) != ed25519.SignatureSize {
		return nil, fmt.Errorf("400 seed_sig must be %d bytes", ed25519.SignatureSize)
	}
	if verify.M < 0 {
		return nil, fmt.Errorf("400 M must be non-negative")
	}
	if verify.M > 255 {
		return nil, fmt.Errorf("400 M must be at most 255")
	}
	// the zero id names no client and cannot locate an original request
	if verify.ClientId == (server.Id{}) {
		return nil, fmt.Errorf("400 client_id must not be zero")
	}
	if beforeState != nil {
		if err := beforeState(); err != nil {
			return nil, err
		}
	}
	// Configuration and all Redis/PostgreSQL state are intentionally resolved
	// only after the complete signed-message shape is present. This prevents
	// the missing-signature fail-open class from reaching mutable state and
	// keeps malformed unauthenticated requests independent of deployment state.
	settings := verifySettings()

	// §9 (V5): shed floods before any crypto or provider-state lookup. the
	// per-source-ip/vpk hard rate limit is the DoS bound on trail-state
	// creation, so its increment + hard-limit early-reject run first, right
	// after the input-shape checks — ahead of the Ed25519 verify and the
	// egress / public-key Redis lookups. only the HARD-limit reject moves up;
	// the soft-limit (poison) `rateOver` is computed later where it feeds
	// `poison`.
	//
	// the source ip is the nginx-forced `$remote_addr` (V11): see
	// session.NewClientSessionFromRequest. §8 attribution and these per-ip
	// limits are sound only because no normal-ingress caller can spoof it; if
	// any ingress path ever reaches POST /verify without that override, this
	// breaks — it is a load-bearing deploy invariant (runbook check).
	sourceIp, sourceIpOk := model.ParseVerifyEgressIp(clientSession.ClientAddress)
	sourceIpStr := "0.0.0.0"
	if sourceIpOk {
		sourceIpStr = sourceIp.String()
	}
	ipCount, vpkCount := model.IncrVerifySeedRates(ctx, sourceIpStr, verify.Vpk, settings)
	if settings.SeedRateHardLimit < ipCount || settings.SeedRateHardLimit < vpkCount {
		// per-ip is the real limit; per-vpk is best-effort only (vpk is
		// unauthenticated caller input, rotatable to reset its counter — V4)
		return nil, fmt.Errorf("429 rate limit exceeded")
	}

	// clamp M (§5.5)
	m := verifyClampM(verify.M)

	// §4.1 step 2: verify seed_sig under vpk (Appendix A.1).
	// note the signed message carries the *requested* M, not the clamp
	seedMessage, err := connect.BuildVerifySeedMessage(verify.Vpk, verify.ClientNonce, byte(verify.M))
	if err != nil {
		return nil, fmt.Errorf("400 %s", err)
	}
	if !connect.VerifyVerifyMessageSignature(verify.Vpk, seedMessage, verify.SeedSig) {
		return nil, fmt.Errorf("400 invalid seed signature")
	}

	// An authenticated identical request keeps its first original response even
	// after key rotation or directory cleanup. No new assignment is sampled.
	if original := model.GetVerifyOriginalRequest(ctx, model.VerifyOriginalRequest{Scope: verifyCurrentOriginalScope(), ClientId: verify.ClientId, Message: seedMessage, Signature: verify.SeedSig}); original != nil {
		body := verifyDecodeOriginal(original)
		model.RestoreVerifyOriginalHeadWindow(ctx, original, settings)
		return verifyDecodeCachedResponse(body.ResponseJson)
	}

	// §4.1 step 1: resolve source ip → seed hop (§8.1)
	var seedClientId *server.Id
	if sourceIpOk {
		seedClientId = model.ResolveVerifyEgress(ctx, sourceIp, settings)
	}

	// §4.1 step 3: vpk must be the caller client_id's registered key (D-7)
	registeredKey, err := model.GetClientPublicKey(ctx, verify.ClientId)
	if err != nil {
		return nil, err
	}
	keyOk := len(registeredKey) == ed25519.PublicKeySize && slices.Equal(registeredKey, verify.Vpk)

	// Only a registered key learns anything of resolution (§9). Its resolved
	// seeds also count against the provider, whose source ips in the two
	// families share one budget, and its unresolved ones are answered as
	// retryable while the step allows (IPV6.md C7: the validator resends on
	// the other family), then poisoned. Any other caller is poisoned as
	// always, through a synthetic seed hop below.
	var providerCount int64
	if keyOk && seedClientId != nil {
		providerCount = model.IncrVerifySeedProviderRate(ctx, sourceIpStr, *seedClientId, settings)
		if settings.SeedRateHardLimit < providerCount {
			return nil, fmt.Errorf("429 rate limit exceeded")
		}
	} else if keyOk && model.IncrVerifyUnattributedSeed(ctx, verify.SeedSig, settings) <= model.VerifyUnattributedAttemptLimit {
		return nil, errVerifySourceUnresolved
	}
	var assignmentExclusions []server.Id
	if keyOk {
		// An unreadable filter is the operator's failure; its text, which can
		// name the filter's path, stays private (router.PrivateErrorsWithInput).
		assignmentExclusions, err = verifySimulationAssignmentExclusions(verify.Vpk)
		if err != nil {
			return nil, err
		}
		if seedClientId != nil && verifySimulationAssignmentExcluded(assignmentExclusions, *seedClientId) {
			return nil, fmt.Errorf("503 validator-local simulated route unavailable")
		}
	}

	// §9: over the soft rate limit → poison (computed from the early counters).
	// per-vpk is best-effort (unauthenticated input); per-source-ip is the real
	// control (V4). D26: the soft tier is validator-configurable and default off
	// (SoftLimitsEnabled=false) so each validator drives its own trail rate; the
	// hard per-source-ip reject above stays as the DoS backstop.
	rateOver := settings.SoftLimitsEnabled &&
		(settings.SeedRateSoftLimit < ipCount || settings.SeedRateSoftLimit < vpkCount || settings.SeedRateSoftLimit < providerCount)

	// §9: concurrent active trail cap per vpk (soft → poison, hard → refuse).
	// The hard cap always applies; D26 gates only the soft → poison tier.
	activeTrails := model.IncrVerifyActiveTrails(ctx, verify.Vpk, settings)
	if settings.ActiveTrailsHardLimit < activeTrails {
		model.DecrVerifyActiveTrails(ctx, verify.Vpk)
		return nil, fmt.Errorf("429 rate limit exceeded")
	}
	capOver := settings.SoftLimitsEnabled && settings.ActiveTrailsSoftLimit < activeTrails

	// §4.1 steps 3-4: the validator may not seed through itself, and the
	// seed hop must be an eligible provider (active provide mode + holds an
	// eligibility token; resolution itself already enforced the §8.2
	// bijection)
	seedEligible := false
	if seedClientId != nil && *seedClientId != verify.ClientId {
		provideModes, err := model.GetProvideModes(ctx, *seedClientId)
		if err == nil && 0 < len(provideModes) {
			seedEligible = model.CheckVerifyEligibilityToken(ctx, *seedClientId, settings)
		}
	}

	poison := seedClientId == nil || !keyOk || !seedEligible || rateOver || capOver

	// §4.1 step 5: create the trail. the seed hop is the validator-chosen
	// entry — excluded from statistics (§7.6): AssignedMs/AssignN stay zero
	now := server.NowUtc()
	nowMs := uint64(now.UnixMilli())
	trailId := server.NewId()
	serverNonce := make([]byte, connect.VerifyNonceSize)
	_, err = rand.Read(serverNonce)
	server.Raise(err)

	var seedHopClientId server.Id
	var seedHopEgressHash [32]byte
	if keyOk && seedClientId != nil {
		// use the resolved hop even when poisoned for another reason, so a
		// caller probing with its own known client_id cannot distinguish.
		// trail[0] names a client only to a registered key: anyone else gets
		// the synthetic hop wherever its source resolves, so an address in a
		// provider's /64 learns nothing of the provider
		seedHopClientId = *seedClientId
		// the seed request's source ip is the seed provider's egress ip;
		// record its egress-IP-hash at the configured granularity (§8.1, D27).
		// sourceIp is valid here — seedClientId resolved from it. The seed hop
		// never scores (§7.6), so it is not pinned to the scoring window; it
		// is keyed with the window in effect, as every published hash is
		seedHopEgressHash = model.VerifyEgressIpHashNow(ctx, sourceIp, settings)
	} else {
		// synthetic: never touches a real provider (§9). deterministic per
		// source ip (V2) so repeated identical seeds return a STABLE trail[0],
		// matching how a real source resolves to one stable provider — a fresh
		// server.NewId() here was a seed-twice-and-compare oracle
		seedHopClientId = verifySyntheticSeedId(sourceIpStr)
		// §9: the poison seed hop carries a synthetic, deterministic
		// egress-IP-hash shaped like a real one (D27) — no observable branch on
		// poison for this field
		seedHopEgressHash = verifySyntheticEgressIpHash(sourceIpStr)
	}

	// §4.1 step 6: both normal and poison trails sample a real routable next
	// hop. Poison replaces only the provider-stat mutation with a timing pad.
	var nextHopClientId server.Id
	var assignN int
	sampleExclusions := make([]server.Id, 0, 2+len(assignmentExclusions))
	sampleExclusions = append(sampleExclusions, seedHopClientId, verify.ClientId)
	sampleExclusions = append(sampleExclusions, assignmentExclusions...)
	nextHop, n := model.SampleVerifyNextHop(ctx, sampleExclusions, settings)
	if nextHop == nil && 0 < settings.CohortSize {
		// A synthetic next hop is still an ASSIGN: the validator records it as
		// an exposure, so each one would add a fresh unknown id to its bounded
		// provider census. With a cohort, assign nothing at all. Real and
		// poison seeds share this refusal, so it reveals nothing per caller.
		model.DecrVerifyActiveTrails(ctx, verify.Vpk)
		return nil, fmt.Errorf("503 verify next hop unavailable")
	}
	if nextHop == nil {
		if !poison {
			// no eligible provider to assign: degrade to poison so the
			// response stays indistinguishable from the working network case
			poison = true
		}
		assignN = model.PadVerifySample(ctx, settings)
		nextHopClientId = server.NewId()
		model.IncrVerifyPoisonCounter(ctx, "assign")
	} else {
		nextHopClientId = *nextHop
		assignN = n
		if poison {
			model.PadVerifySample(ctx, settings)
			model.IncrVerifyPoisonCounter(ctx, "assign")
		}
	}

	signingKey := verifySigningKey()
	trail := &model.VerifyTrail{
		TrailId:     trailId,
		ClientId:    verify.ClientId,
		Vpk:         verify.Vpk,
		ServerNonce: serverNonce,
		M:           m,
		ServerKeyId: signingKey.ServerKeyId,
		Status:      model.VerifyTrailStatusActive,
		Poison:      poison,
		CreateMs:    nowMs,
		ActivityMs:  nowMs,
		Hops: []*model.VerifyTrailHop{
			{
				ClientId:     seedHopClientId,
				ConfirmedMs:  nowMs,
				Seed:         true,
				EgressIpHash: seedHopEgressHash,
			},
		},
		Pending: &model.VerifyTrailHop{
			ClientId:   nextHopClientId,
			AssignedMs: nowMs,
			AssignN:    assignN,
		},
	}

	// §4.1 step 6: ASSIGN over the confirmed hops plus the pending hop
	// (Appendix A.3)
	assignMessage, err := connect.BuildVerifyAssignMessage(
		signingKey.ServerKeyId,
		connect.Id(trailId),
		serverNonce,
		verify.Vpk,
		byte(m),
		verifyConnectIds([]server.Id{seedHopClientId, nextHopClientId}),
	)
	server.Raise(err)
	assignSig := connect.SignVerifyMessage(signingKey.PrivateKey, assignMessage)

	result := &connect.VerifyAssignResult{
		TrailId:     connect.Id(trailId),
		ServerNonce: serverNonce,
		Trail:       verifyConnectIds([]server.Id{seedHopClientId}),
		NextHop:     connect.Id(nextHopClientId),
		M:           m,
		ServerKeyId: signingKey.ServerKeyId,
		AssignSig:   assignSig,
	}

	// §4.1 step 7: persist trail + cached response (§4.3)
	responseJson := verifyEncodeCachedResponse(&verifyCachedResponse{Assign: result})
	if !trail.Poison {
		model.SnapshotVerifyProviderNetwork(ctx, trail.Hops[0])
		model.SnapshotVerifyProviderNetwork(ctx, trail.Pending)
		original := verifyRetainOriginal(ctx, 0, trail, seedMessage, verify.SeedSig, responseJson)
		retained := verifyDecodeOriginal(original)
		if retained.Trail.TrailId != trail.TrailId {
			// A simultaneous writer won the durable request identity. Its first
			// original response wins; do not regress a later Redis projection.
			model.DecrVerifyActiveTrails(ctx, verify.Vpk)
			model.RestoreVerifyOriginalHeadWindow(ctx, original, settings)
			return verifyDecodeCachedResponse(retained.ResponseJson)
		}
		model.PublishVerifyOriginal(ctx, original, settings)
	} else {
		model.CreateVerifyTrail(ctx, trail, responseJson, settings)
		// Poison trails have no durable original and keep their Redis window.
		model.SetVerifyTrailHeadWindow(ctx, trailId, m, settings)
	}

	if glog.V(2) {
		glog.Infof("[verify]seed trail %s depth 1/%d (poison=%t)\n", trailId, m, poison)
	}
	return result, nil
}

// verifyExtend implements the §4.2 EXTEND checklist plus the §4.3 idempotent
// replay and §4.4 failure handling. Poison trails run the identical path
// except that provider-stat writes are replaced by pads. Pending poison hops
// are real eligible providers selected by the same sampler, so source
// attribution and the complete depth-M routing path remain executable.
func verifyExtend(
	verify *VerifyArgs,
	clientSession *session.ClientSession,
) (any, error) {
	ctx := clientSession.Ctx
	settings := verifySettings()

	if len(verify.ExtendSig) != ed25519.SignatureSize {
		return nil, fmt.Errorf("400 extend_sig must be %d bytes", ed25519.SignatureSize)
	}
	if len(verify.Trail) == 0 || connect.VerifyMMax < len(verify.Trail) {
		return nil, fmt.Errorf("400 trail must have 1 to %d hops", connect.VerifyMMax)
	}
	trailId := *verify.TrailId

	// §9 (V4): meter the EXTEND path per source ip before the trail load and
	// lock. EXTEND is otherwise unmetered and drives the mutating
	// read-modify-write, so this is its per-source-ip DoS bound, complementing
	// the SEED per-ip limit. the source ip is the nginx-forced `$remote_addr`
	// (V11): see session.NewClientSessionFromRequest — §8 attribution and this
	// limit are sound only because normal-ingress callers cannot spoof it.
	sourceIp, sourceIpOk := model.ParseVerifyEgressIp(clientSession.ClientAddress)
	sourceIpStr := "0.0.0.0"
	if sourceIpOk {
		sourceIpStr = sourceIp.String()
	}
	if settings.ExtendRateHardLimit < model.IncrVerifyExtendRate(ctx, sourceIpStr, settings) {
		return nil, fmt.Errorf("429 rate limit exceeded")
	}

	// §4.2 step 1: resolve source ip → hop (§8.1), unconditionally, so the
	// lookup cost does not depend on what follows
	var sourceClientId *server.Id
	if sourceIpOk {
		sourceClientId = model.ResolveVerifyEgress(ctx, sourceIp, settings)
	}
	// V4: a resolved source also counts against its provider, whose source ips
	// in the two families share one EXTEND budget. An unresolved source pays
	// the same on a scratch counter, so the work before the trail loads does
	// not depend on resolution (§9).
	if sourceClientId != nil {
		if settings.ExtendRateHardLimit < model.IncrVerifyExtendProviderRate(ctx, sourceIpStr, *sourceClientId, settings) {
			return nil, fmt.Errorf("429 rate limit exceeded")
		}
	} else {
		model.PadVerifyExtendProviderRate(ctx, sourceIpStr, settings)
	}

	// §4.2 step 2: load the trail
	trail := model.GetVerifyTrail(ctx, trailId)
	if trail == nil {
		if original := model.GetLatestVerifyOriginal(ctx, trailId); original != nil {
			trail = verifyDecodeOriginal(original).Trail
		} else {
			return nil, fmt.Errorf("400 trail not found")
		}
	}

	var confirmedIds []server.Id
	replayConfirmed := func(trail *model.VerifyTrail, confirmedIds []server.Id) (any, bool, error) {
		if !slices.Equal(verify.Trail, confirmedIds) {
			return nil, false, nil
		}
		replayMessage, err := connect.BuildVerifyExtendMessage(
			connect.Id(trailId),
			trail.ServerNonce,
			trail.Vpk,
			byte(trail.M),
			verifyConnectIds(verify.Trail),
		)
		if err != nil {
			// the caller's hops are already bounded, so this is stored state
			// that cannot rebuild its own message: an internal failure
			return nil, true, err
		}
		if !connect.VerifyVerifyMessageSignature(trail.Vpk, replayMessage, verify.ExtendSig) {
			return nil, true, fmt.Errorf("400 invalid extend signature")
		}
		if trail.Status == model.VerifyTrailStatusExpired {
			return nil, true, &verifyExtendFailure{reason: "retained-expiry"}
		}
		responseJson, ok := model.GetVerifyTrailResponse(ctx, trailId)
		if !ok {
			return nil, true, fmt.Errorf("400 trail not found")
		}
		result, err := verifyDecodeCachedResponse(responseJson)
		return result, true, err
	}

	// V3: serialize the mutating read-modify-write below (confirm+assign /
	// complete) with a short per-trail lock, so two concurrent identical valid
	// EXTENDs cannot both confirm the same pending hop (double-counting c_Y,
	// corrupting the hop list, and stuffing the latency histogram). Replays use
	// the same fence: reading trail state and its cached response separately
	// outside the lock could pair a depth-N replay with a concurrently written
	// depth-(N+1) response. The state is reloaded after acquisition because
	// another holder can commit between the first load and SETNX. On contention
	// return 409; the caller retries idempotently. The single defer covers every
	// early return in the fenced path.
	if verifyExtendBeforeTrailLock != nil {
		verifyExtendBeforeTrailLock()
	}
	trailLockToken := model.AcquireVerifyTrailLock(ctx, trailId, model.VerifyTrailMutationLockTtl(settings, trail.M))
	if trailLockToken == "" {
		return nil, fmt.Errorf("409 trail busy")
	}
	defer model.ReleaseVerifyTrailLock(ctx, trailId, trailLockToken)

	// The lock protects this snapshot through the matching write below. A
	// request that became a replay while waiting returns the newly cached
	// response without mutating state or accounting twice.
	trail = verifyRecoverOriginal(ctx, trailId, model.GetVerifyTrail(ctx, trailId), settings)
	if trail == nil {
		return nil, fmt.Errorf("400 trail not found")
	}
	confirmedIds = verifyConfirmedIds(trail)
	if result, matched, err := replayConfirmed(trail, confirmedIds); matched {
		return result, err
	}
	assignmentExclusions, err := verifySimulationAssignmentExclusions(trail.Vpk)
	if err != nil {
		return nil, err
	}

	// §4.2 step 2: require active and not expired
	if trail.Status != model.VerifyTrailStatusActive {
		return nil, fmt.Errorf("400 trail not active")
	}
	if trail.Pending == nil {
		return nil, fmt.Errorf("400 trail not active")
	}
	if verifySimulationAssignmentExcluded(assignmentExclusions, trail.Pending.ClientId) {
		verifyFailTrail(ctx, trail)
		return nil, fmt.Errorf("503 validator-local simulated route unavailable")
	}

	now := server.NowUtc()
	nowMs := uint64(now.UnixMilli())

	// §4.4: the pending hop must confirm within StepTimeout
	deadlineMs := trail.Pending.AssignedMs + uint64(settings.StepTimeout.Milliseconds())
	if deadlineMs < nowMs {
		return nil, rejectVerifyExtend(ctx, trail, "step-expired")
	}

	// §4.2 step 3: the submitted trail must equal the confirmed hops plus
	// the single pending hop — history cannot be rewritten
	expectedTrail := append(slices.Clone(confirmedIds), trail.Pending.ClientId)
	if !slices.Equal(verify.Trail, expectedTrail) {
		return nil, rejectVerifyExtend(ctx, trail, "path-mismatch")
	}

	// §4.2 step 4: verify extend_sig under the trail's vpk over the
	// canonical path (Appendix A.2)
	extendMessage, err := connect.BuildVerifyExtendMessage(
		connect.Id(trailId),
		trail.ServerNonce,
		trail.Vpk,
		byte(trail.M),
		verifyConnectIds(verify.Trail),
	)
	if err != nil {
		return nil, rejectVerifyExtend(ctx, trail, "invalid-signature-message")
	}
	if !connect.VerifyVerifyMessageSignature(trail.Vpk, extendMessage, verify.ExtendSig) {
		return nil, rejectVerifyExtend(ctx, trail, "signature-mismatch")
	}
	// A drained owner can permanently close this exact extension. The durable
	// retention fence checks again before any confirmation is published.
	if original := model.GetVerifyOriginalRequest(ctx, model.VerifyOriginalRequest{Scope: verifyCurrentOriginalScope(), ClientId: trail.ClientId, Message: extendMessage, Signature: verify.ExtendSig}); original != nil {
		body := verifyDecodeOriginal(original)
		return verifyDecodeCachedResponse(body.ResponseJson)
	}

	// §4.2 step 5: the request truly egressed from the assigned provider. This
	// check applies identically to normal and poison shadow routes. A source
	// that resolves to no provider, or to another one (co-located providers
	// behind one NAT or in one /64 that indexed different families), is
	// answered as retryable, with nothing changed, while the step allows: the
	// validator resends the identical body on the other family (IPV6.md C7).
	// Then the trail fails as before, a genuine misroute included.
	if sourceClientId == nil || *sourceClientId != trail.Pending.ClientId {
		reason := "source-egress-unresolved"
		if sourceClientId != nil {
			reason = "source-egress-mismatch"
		}
		if attempt := model.IncrVerifyUnattributedExtend(ctx, trailId, len(trail.Hops), nowMs, settings); attempt <= model.VerifyUnattributedAttemptLimit {
			glog.Infof("[verify]EXTEND retryable trail=%s depth=%d pending=%s reason=%s attempt=%d\n", trail.TrailId, len(trail.Hops)+1, trail.Pending.ClientId, reason, attempt)
			return nil, errVerifySourceUnresolved
		}
		return nil, rejectVerifyExtend(ctx, trail, reason)
	}

	// §4.2 step 6: confirm the hop, stamp server time (§3.4), record
	// per-step latency at the instant of confirmation (§7.5). With
	// HopLatencyFromAttributedAttempt the latency counts from the server's
	// last answer on the step: the ASSIGN, or the step's last retryable
	// answer, after which the attributed resend went. The hop's AssignedMs
	// carries that start, so every reader of ConfirmedMs − AssignedMs (the
	// stats, the published percentiles, the receipts) counts the attributed
	// attempt only. Off, and for a step with no retryable answer, the hop
	// keeps its ASSIGN time; the step deadline is always the pending hop's.
	startMs := trail.Pending.AssignedMs
	if settings.HopLatencyFromAttributedAttempt {
		if answeredMs := model.GetVerifyUnattributedExtendAnsweredMs(ctx, trailId, len(trail.Hops)); startMs < answeredMs {
			startMs = min(answeredMs, nowMs)
		}
	}
	confirmedHop := &model.VerifyTrailHop{
		ClientId:     trail.Pending.ClientId,
		NetworkId:    trail.Pending.NetworkId,
		NetworkIssue: trail.Pending.NetworkIssue,
		AssignedMs:   startMs,
		ConfirmedMs:  nowMs,
		AssignN:      trail.Pending.AssignN,
		// §4.2 step 5 passed, so the confirming request's source ip is this
		// provider's egress ip — record the egress-IP-hash at the configured
		// granularity (§8.1, §3.3, D27) the provider pinned for the trail's
		// scoring window, so it scores one prefix a window. Computed
		// unconditionally with the same Redis work: a poison trail only
		// reads the pin, never sets it.
		EgressIpHash: model.PinVerifyHopEgressIpHash(ctx, trail.Pending.ClientId, sourceIp, model.GetVerifyTrailHeadWindow(ctx, trailId, settings), trail.Poison, settings),
	}
	if trail.Poison {
		model.IncrVerifyPoisonCounter(ctx, "confirm")
	}

	confirmedHops := append(slices.Clone(trail.Hops), confirmedHop)
	depth := len(confirmedHops)
	confirmedHopIds := make([]server.Id, depth)
	for i, hop := range confirmedHops {
		confirmedHopIds[i] = hop.ClientId
	}
	serverKey := verifyServerKeyById(trail.ServerKeyId)

	// §4.2 step 7: depth == M → FINAL + publish; else assign the next hop
	if trail.M <= depth {
		proofHops := make([]connect.VerifyProofHop, depth)
		for i, hop := range confirmedHops {
			proofHops[i] = connect.VerifyProofHop{
				ClientId: connect.Id(hop.ClientId),
				TimeMs:   hop.ConfirmedMs,
				// each hop's stored egress-IP-hash goes into the FINAL proof; it
				// is inside the signed FINAL message (BuildVerifyFinalMessage
				// already appends it), so the server attests which IP-prefix
				// each hop egressed from and a fleet cannot forge its IPs (D27)
				EgressIpHash: hop.EgressIpHash,
			}
		}
		finalMessage, err := connect.BuildVerifyFinalMessage(
			serverKey.ServerKeyId,
			connect.Id(trailId),
			trail.ServerNonce,
			trail.Vpk,
			byte(trail.M),
			proofHops,
		)
		server.Raise(err)
		// §7.6: v1 coverage is the M server-confirmed hops with the validator's
		// seed hop excluded (M-1). Guard M>=1 so the unsigned subtraction cannot
		// underflow (BuildVerifyFinalMessage above already rejects M==0).
		if trail.M < 1 {
			return nil, fmt.Errorf("400 trail M must be at least 1")
		}
		coverage := uint64(trail.M - 1)
		// Release 1.0 signs the canonical FINAL bytes directly. Coverage is
		// deterministic M-1 measurement metadata; the parked effort-bounty
		// digest is not part of the active protocol.
		finalSig := connect.SignVerifyMessage(serverKey.PrivateKey, finalMessage)

		proof := &connect.VerifyProof{
			Header: connect.VerifyProofHeader{
				TrailId:     connect.Id(trailId),
				ServerNonce: trail.ServerNonce,
				Vpk:         trail.Vpk,
				M:           trail.M,
			},
			Hops:        proofHops,
			ServerKeyId: serverKey.ServerKeyId,
			// deterministic measurement metadata (seed excluded)
			Coverage: coverage,
			FinalSig: finalSig,
			// the depth-M EXTEND endorses the entire path (§3.2); its wire
			// name is verifier_sig (§3.3)
			VerifierSig: verify.ExtendSig,
		}
		result := &connect.VerifyFinalResult{
			Status: connect.VerifyStatusComplete,
			Proof:  proof,
		}

		if !trail.Poison {
			nextTrail := *trail
			nextTrail.Hops = confirmedHops
			nextTrail.Pending = nil
			nextTrail.Status = model.VerifyTrailStatusComplete
			nextTrail.ActivityMs = nowMs
			original := verifyRetainOriginal(ctx, len(trail.Hops), &nextTrail, extendMessage, verify.ExtendSig, verifyEncodeCachedResponse(&verifyCachedResponse{Final: result}))
			retained := model.PublishVerifyOriginal(ctx, original, settings)
			decoded, err := verifyDecodeCachedResponse(retained.ResponseJson)
			server.Raise(err)
			result = decoded.(*connect.VerifyFinalResult)
		} else {
			model.CompleteVerifyTrail(ctx, trail, confirmedHop, verifyEncodeCachedResponse(&verifyCachedResponse{Final: result}), settings)
		}
		model.DecrVerifyActiveTrails(ctx, trail.Vpk)

		if glog.V(2) {
			glog.Infof("[verify]complete trail %s depth %d (poison=%t)\n", trailId, depth, trail.Poison)
		}
		return result, nil
	}

	// sample the next hop (§5.1): without replacement within the trail,
	// excluding the validator's own client id. Poison uses the same routable
	// population and substitutes a pad for the stats write.
	var nextHopClientId server.Id
	var assignN int
	sampled := false
	excludeClientIds := append(slices.Clone(confirmedHopIds), trail.ClientId)
	excludeClientIds = append(excludeClientIds, assignmentExclusions...)
	nextHop, n := model.SampleVerifyNextHop(ctx, excludeClientIds, settings)
	if nextHop != nil {
		nextHopClientId = *nextHop
		assignN = n
		sampled = true
		if trail.Poison {
			model.PadVerifySample(ctx, settings)
			model.IncrVerifyPoisonCounter(ctx, "assign")
		}
	}
	if !sampled {
		if !trail.Poison {
			// a real trail with no assignable provider cannot continue and
			// cannot be completed honestly: fail it without blame (there is
			// no unreached assigned hop)
			nextTrail := *trail
			nextTrail.Hops = confirmedHops
			nextTrail.Pending = nil
			nextTrail.Status = model.VerifyTrailStatusExpired
			nextTrail.ActivityMs = nowMs
			original := verifyRetainOriginal(ctx, len(trail.Hops), &nextTrail, extendMessage, verify.ExtendSig, "")
			model.PublishVerifyOriginal(ctx, original, settings)
			model.DecrVerifyActiveTrails(ctx, trail.Vpk)
			return nil, &verifyExtendFailure{reason: "next-hop-unavailable"}
		}
		if 0 < settings.CohortSize {
			// as in verifySeed, never name a synthetic hop under a cohort; the
			// poison trail fails with the response a real trail gets
			verifyFailTrail(ctx, trail)
			return nil, &verifyExtendFailure{reason: "next-hop-unavailable"}
		}
		assignN = model.PadVerifySample(ctx, settings)
		nextHopClientId = server.NewId()
		model.IncrVerifyPoisonCounter(ctx, "assign")
	}

	newPending := &model.VerifyTrailHop{
		ClientId:   nextHopClientId,
		AssignedMs: nowMs,
		AssignN:    assignN,
	}

	assignMessage, err := connect.BuildVerifyAssignMessage(
		serverKey.ServerKeyId,
		connect.Id(trailId),
		trail.ServerNonce,
		trail.Vpk,
		byte(trail.M),
		verifyConnectIds(append(slices.Clone(confirmedHopIds), nextHopClientId)),
	)
	server.Raise(err)
	assignSig := connect.SignVerifyMessage(serverKey.PrivateKey, assignMessage)

	result := &connect.VerifyAssignResult{
		TrailId:     connect.Id(trailId),
		ServerNonce: trail.ServerNonce,
		Trail:       verifyConnectIds(confirmedHopIds),
		NextHop:     connect.Id(nextHopClientId),
		M:           trail.M,
		ServerKeyId: serverKey.ServerKeyId,
		AssignSig:   assignSig,
	}

	responseJson := verifyEncodeCachedResponse(&verifyCachedResponse{Assign: result})
	if !trail.Poison {
		model.SnapshotVerifyProviderNetwork(ctx, newPending)
		nextTrail := *trail
		nextTrail.Hops = confirmedHops
		nextTrail.Pending = newPending
		nextTrail.ActivityMs = nowMs
		original := verifyRetainOriginal(ctx, len(trail.Hops), &nextTrail, extendMessage, verify.ExtendSig, responseJson)
		retained := model.PublishVerifyOriginal(ctx, original, settings)
		decoded, err := verifyDecodeCachedResponse(retained.ResponseJson)
		server.Raise(err)
		result = decoded.(*connect.VerifyAssignResult)
	} else {
		model.ConfirmVerifyHopAndAssign(ctx, trail, confirmedHop, newPending, responseJson, settings)
	}

	if glog.V(2) {
		glog.Infof("[verify]extend trail %s depth %d/%d (poison=%t)\n", trailId, depth, trail.M, trail.Poison)
	}
	return result, nil
}

// verifyFailTrail applies §4.4: mark the trail expired, release the vpk's
// active-trail slot, and, for real trails, persist the expired record. The
// failure is attributed to the pending hop by construction (its assignment
// was counted at ASSIGN time and no confirmation ever will be, §7.2).
func verifyFailTrail(ctx context.Context, trail *model.VerifyTrail) {
	if !trail.Poison {
		model.InsertVerifyTrail(ctx, model.NewExpiredVerifyTrailRow(trail))
	}
	model.ExpireVerifyTrail(ctx, trail.TrailId)
	model.DecrVerifyActiveTrails(ctx, trail.Vpk)
	if glog.V(2) {
		glog.Infof("[verify]failed trail %s depth %d (poison=%t)\n", trail.TrailId, len(trail.Hops), trail.Poison)
	}
}

// The answer to a registered validator's SEED whose source resolves to no
// provider, or to a valid EXTEND whose source resolves to no provider or to
// another than the pending one (§8.1), while its step allows another
// attempt: nothing changed, and the caller resends the identical body
// through the same hop, its tunnel trying the other family first (IPV6.md
// C7). 421 Misdirected Request marks it retryable; the body is the reason.
var errVerifySourceUnresolved = errors.New("421 source-egress-unresolved")

// Internal diagnosis cannot reveal which failure branch a remote caller hit.
// Error retains the protocol's identical HTTP status and response text.
type verifyExtendFailure struct{ reason string }

// The private reason never becomes an HTTP oracle for source eligibility.
func (self *verifyExtendFailure) Error() string { return "400 trail failed" }

// Records only bounded branch labels and existing public trail/provider ids.
// No signatures, keys, request bodies, or source addresses enter the log.
func rejectVerifyExtend(ctx context.Context, trail *model.VerifyTrail, reason string) error {
	verifyFailTrail(ctx, trail)
	pending := server.Id{}
	if trail.Pending != nil {
		pending = trail.Pending.ClientId
	}
	glog.Infof("[verify]EXTEND rejected trail=%s depth=%d pending=%s reason=%s\n", trail.TrailId, len(trail.Hops)+1, pending, reason)
	return &verifyExtendFailure{reason: reason}
}

// VerifyKey is one published server verification key (§3.5).
type VerifyKey struct {
	ServerKeyId byte   `json:"server_key_id"`
	PublicKey   []byte `json:"public_key"`
}

// GetVerifyKeysResult backs `GET /verify/keys`: all historical server public
// keys by `server_key_id`, so third parties can verify published proofs
// across rotations (§3.5). Unauthenticated by design.
type GetVerifyKeysResult struct {
	Keys []*VerifyKey `json:"keys"`
}

type GetVerifyEvidenceArgs struct {
	From             time.Time
	To               time.Time
	Limit            int
	IncludeOriginals bool
}

type PublicVerifyStatsRow struct {
	PeriodStart    time.Time `json:"period_start"`
	PeriodEnd      time.Time `json:"period_end"`
	ClientId       server.Id `json:"client_id"`
	Assignments    uint64    `json:"assignments"`
	Confirmations  uint64    `json:"confirmations"`
	ReliabilityPPM uint32    `json:"reliability_ppm"`
	LatencyP50Ms   *int      `json:"latency_p50_ms,omitempty"`
	LatencyP90Ms   *int      `json:"latency_p90_ms,omitempty"`
	LatencyP99Ms   *int      `json:"latency_p99_ms,omitempty"`
}

type GetVerifyStatsResult struct {
	Schema          string `json:"schema"`
	Profile         string `json:"profile"`
	PolicyHash      string `json:"policy_hash"`
	EgressHashKeyId string `json:"egress_hash_key_id"`
	// the egress hash scheme in effect once the window in effect is keyed
	// with its own key (provider sweep Q5): the scheme the
	// subnet's amendment names, which keys each settlement epoch's hashes
	// with a key of its own. Absent before.
	EgressHashSchemeId string                  `json:"egress_hash_scheme_id,omitempty"`
	Rows               []*PublicVerifyStatsRow `json:"rows"`
}

type PublicVerifyProofRow struct {
	TrailId       server.Id       `json:"trail_id"`
	Vpk           []byte          `json:"vpk"`
	ServerKeyId   byte            `json:"server_key_id"`
	ServerNonce   []byte          `json:"server_nonce"`
	Depth         int             `json:"depth"`
	Status        int             `json:"status"`
	Hops          json.RawMessage `json:"hops"`
	FinalSig      []byte          `json:"final_sig,omitempty"`
	VerifierSig   []byte          `json:"verifier_sig,omitempty"`
	CreateTime    time.Time       `json:"create_time"`
	CompleteTime  *time.Time      `json:"complete_time,omitempty"`
	OriginalState []byte          `json:"original_state,omitempty"`
}

type GetVerifyProofsResult struct {
	Schema              string                            `json:"schema"`
	Profile             string                            `json:"profile"`
	PolicyHash          string                            `json:"policy_hash"`
	Rows                []*PublicVerifyProofRow           `json:"rows"`
	OriginalTransitions []*model.VerifyOriginalTransition `json:"original_transitions,omitempty"`
	OriginalCoverage    string                            `json:"original_coverage,omitempty"`
	OriginalTruncated   bool                              `json:"original_truncated,omitempty"`
}

func verifyEvidenceRange(args *GetVerifyEvidenceArgs, defaultLimit, maxLimit int) (time.Time, time.Time, int, error) {
	if args == nil {
		args = &GetVerifyEvidenceArgs{}
	}
	to := args.To.UTC()
	if to.IsZero() {
		to = server.NowUtc()
	}
	from := args.From.UTC()
	if from.IsZero() {
		from = to.Add(-31 * 24 * time.Hour)
	}
	if !from.Before(to) || to.Sub(from) > 93*24*time.Hour {
		return time.Time{}, time.Time{}, 0, fmt.Errorf("400 evidence range must be positive and at most 93 days")
	}
	limit := args.Limit
	if limit == 0 {
		limit = defaultLimit
	}
	if limit < 1 || limit > maxLimit {
		return time.Time{}, time.Time{}, 0, fmt.Errorf("400 evidence limit must be 1..%d", maxLimit)
	}
	return from, to, limit, nil
}

// GetVerifyStats exposes operator-observed rollups for audit/reconstruction.
// Validators intentionally do not consume this endpoint for Q_n.
func GetVerifyStats(args *GetVerifyEvidenceArgs, clientSession *session.ClientSession) (*GetVerifyStatsResult, error) {
	from, to, limit, err := verifyEvidenceRange(args, 10_000, 100_000)
	if err != nil {
		return nil, err
	}
	settings := verifySettings()
	result := &GetVerifyStatsResult{
		Schema:             "urnetwork-verify-stats-index-v1",
		EgressHashKeyId:    settings.EgressHashKeyId,
		EgressHashSchemeId: model.VerifyEgressHashSchemeIdNow(clientSession.Ctx, settings),
	}
	if cfg := stConfig(); cfg != nil {
		result.Profile = cfg.Profile
		result.PolicyHash = fmt.Sprintf("0x%x", cfg.PolicyHash)
	}
	for _, row := range model.ListVerifyProviderStats(clientSession.Ctx, from, to, limit) {
		assignments, confirmations := uint64(0), uint64(0)
		if row.Assignments > 0 {
			assignments = uint64(row.Assignments)
		}
		if row.Confirmations > 0 {
			confirmations = uint64(row.Confirmations)
		}
		result.Rows = append(result.Rows, &PublicVerifyStatsRow{
			PeriodStart: row.PeriodStart.UTC(), PeriodEnd: row.PeriodEnd.UTC(), ClientId: row.ClientId,
			Assignments: assignments, Confirmations: confirmations,
			ReliabilityPPM: protocol.ReliabilityPPM(confirmations, assignments, uint64(settings.ReliabilityAMin)),
			LatencyP50Ms:   row.LatencyP50Ms, LatencyP90Ms: row.LatencyP90Ms, LatencyP99Ms: row.LatencyP99Ms,
		})
	}
	return result, nil
}

// GetVerifyProofs exposes signed, non-poison FINAL/expired records. Each
// completed row is independently verifiable with /verify/keys.
func GetVerifyProofs(args *GetVerifyEvidenceArgs, clientSession *session.ClientSession) (*GetVerifyProofsResult, error) {
	from, to, limit, err := verifyEvidenceRange(args, 1_000, 10_000)
	if err != nil {
		return nil, err
	}
	result := &GetVerifyProofsResult{Schema: "urnetwork-verify-proof-index-v1"}
	includeOriginals := args != nil && args.IncludeOriginals
	if includeOriginals {
		limit = min(limit, 256)
		result.OriginalCoverage = "operator_index_only"
		result.OriginalTransitions = model.ListVerifyOriginals(clientSession.Ctx, from, to, limit+1)
		if len(result.OriginalTransitions) > limit {
			result.OriginalTruncated = true
			result.OriginalTransitions = result.OriginalTransitions[:limit]
		}
	}
	if cfg := stConfig(); cfg != nil {
		result.Profile = cfg.Profile
		result.PolicyHash = fmt.Sprintf("0x%x", cfg.PolicyHash)
	}
	for _, row := range model.ListVerifyTrailRows(clientSession.Ctx, from, to, limit) {
		hops := json.RawMessage(row.HopsJson)
		if !json.Valid(hops) {
			return nil, fmt.Errorf("stored verify proof %s has invalid hops JSON", row.TrailId)
		}
		var originalState []byte
		if includeOriginals {
			originalState = row.OriginalState
		}
		result.Rows = append(result.Rows, &PublicVerifyProofRow{
			TrailId: row.TrailId, Vpk: row.Vpk, ServerKeyId: row.ServerKeyId,
			ServerNonce: row.ServerNonce, Depth: row.Depth, Status: row.Status, Hops: hops,
			FinalSig: row.FinalSig, VerifierSig: row.VerifierSig,
			CreateTime: row.CreateTime.UTC(), CompleteTime: row.CompleteTime,
			OriginalState: originalState,
		})
	}
	return result, nil
}

func GetVerifyKeys(
	clientSession *session.ClientSession,
) (*GetVerifyKeysResult, error) {
	keys := []*VerifyKey{}
	for _, serverKey := range verifyServerKeys() {
		keys = append(keys, &VerifyKey{
			ServerKeyId: serverKey.ServerKeyId,
			PublicKey:   serverKey.PrivateKey.Public().(ed25519.PublicKey),
		})
	}
	return &GetVerifyKeysResult{
		Keys: keys,
	}, nil
}
