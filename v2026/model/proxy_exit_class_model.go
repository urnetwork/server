package model

// The residential exit lock (HOSTED-PROXY-RESIDENTIAL-LOCK.md). A Pro hosted
// proxy created with `proxy_config.exit_class: residential` exits only through
// providers whose egress address our ARIN classification places on a consumer
// access ISP, and whose connection address does too.
//
// The two facts it reads, and where each comes from:
//   - the egress address's class: the egress probe's ingest
//     (controller/provider_egress_location_controller.go) classifies the
//     address the operator's /ip echo saw through the provider's tunnel with
//     the serving ARIN database, and stores the class beside the address's
//     keyed hash. The address itself is never stored, here or anywhere;
//   - the connection address's class: the reliability rollup's ARIN flags
//     (network_client_location_reliability.arin_risk and arin_non_quality),
//     written from each live connection's own lookup.
//
// A provider is residential when its egress class is `residential` and no
// older than ResidentialExitSettings.ClassMaxAge, and its rollup carries
// neither ARIN flag. Every other provider, unclassified included, is not:
// the lock never falls back to an unclassified or a non-residential exit.

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The exit classes a proxy may require (ProxyConfig.ExitClass,
// FindProviders2Args.ExitClass). Empty requires none.
const ExitClassResidential = "residential"

var errUnknownExitClass = errors.New(`exit_class must be "residential".`)

// ValidateExitClass refuses an exit class this server cannot enforce: a
// filter it cannot interpret must never silently widen to every exit.
func ValidateExitClass(exitClass string) error {
	switch exitClass {
	case "", ExitClassResidential:
		return nil
	default:
		return errUnknownExitClass
	}
}

// The class an egress probe's address is stored with
// (provider_egress_location.egress_class). They are the ARIN policy-two
// states (arindbctl/ARINDB.md, "Subscriber state and independent risk"), with
// the clean label named for what it means to a proxy customer.
const (
	// A reviewed consumer access ISP (home broadband or mobile) subscriber
	// address with no risk: server.ArinInfo.QualityVerified, the label
	// arindbctl validates against RIPE Atlas.
	ProviderEgressClassResidential = "residential"
	// reviewed proxy, VPN, Tor, virtual ISP or geographic risk
	ProviderEgressClassRisk = "risk"
	// reviewed contrary use: hosting, transit, a datacentre
	ProviderEgressClassExcluded = "excluded"
	// no reviewed identity: most hosting and unknown space
	ProviderEgressClassUnknown = "unknown"
	// conflicting reviewed evidence
	ProviderEgressClassAmbiguous = "ambiguous"
	// no ARIN record could be read, or the record predates policy two
	ProviderEgressClassUnclassified = ""
)

// ProviderEgressClassForArinInfo is the class one ARIN lookup gives an egress
// address. Only a verified subscriber without risk is residential; a lookup
// that is missing, failed, overridden or of a legacy database never is.
func ProviderEgressClassForArinInfo(info *server.ArinInfo) string {
	switch {
	case info == nil:
		return ProviderEgressClassUnclassified
	case info.QualityVerified():
		return ProviderEgressClassResidential
	case info.DatabaseBuildEpoch <= 0 || info.QualityPolicyVersion != 2:
		return ProviderEgressClassUnclassified
	case info.Risk:
		return ProviderEgressClassRisk
	}
	switch info.QualityState {
	case ProviderEgressClassExcluded, ProviderEgressClassUnknown, ProviderEgressClassAmbiguous:
		return info.QualityState
	}
	return ProviderEgressClassUnclassified
}

// The lock's tunables (connect/CODESTYLE.md "Tunables live in settings").
type ResidentialExitSettings struct {
	// An egress class older than this admits no provider. The egress probe
	// refreshes a provider about every four hours
	// (ProviderEgressProbeRefreshAge), and a unique exit's key is trusted as
	// long as this (UniqueExitSettings.EgressKeyMaxAge), so the two expire
	// together. Non-positive admits no provider at all.
	ClassMaxAge time.Duration
	// Providers read per statement of the lock's read. At least one.
	ReadBatchSize int
}

func DefaultResidentialExitSettings() *ResidentialExitSettings {
	return &ResidentialExitSettings{
		ClassMaxAge:   24 * time.Hour,
		ReadBatchSize: 256,
	}
}

var residentialExitSettingsOverride atomic.Pointer[ResidentialExitSettings]

func GetResidentialExitSettings() *ResidentialExitSettings {
	if settings := residentialExitSettingsOverride.Load(); settings != nil {
		return settings
	}
	return DefaultResidentialExitSettings()
}

func Testing_SetResidentialExitSettings(settings *ResidentialExitSettings) func() {
	previous := residentialExitSettingsOverride.Swap(settings)
	return func() {
		residentialExitSettingsOverride.Store(previous)
	}
}

// SetProviderEgressKeyAndClass stores the keyed egress of a probe and the
// class its address was given, with no carrier facts
// (SetProviderEgressKeyClassAndCarrier).
func SetProviderEgressKeyAndClass(
	ctx context.Context,
	clientId server.Id,
	exitIp netip.Addr,
	egressClass string,
	classDatabaseBuildEpoch int64,
	observedAt time.Time,
) {
	SetProviderEgressKeyClassAndCarrier(ctx, clientId, exitIp, egressClass, classDatabaseBuildEpoch, nil, observedAt)
}

// SetProviderEgressKeyClassAndCarrier stores the keyed egress of a probe the
// location ingest just placed, the class its address was given, and its
// carrier facts (provider_carrier_model.go), in one write: the class and the
// carrier always describe the key beside them, and a key stored without
// carrier facts (nil) clears the previous key's. The address is hashed here
// and dropped. A probe that sees the same key again counts it stable; a new
// key restarts the count. Older probes never overwrite newer ones.
//
// During a key cutover (provider sweep Q5) the address is also keyed
// under the second secret, kept as egress_key_alt, so the allocator and the
// sweeper know a stored key of either secret as this address; and a key the
// last probe stored under either secret is the same address, so the count
// goes on.
func SetProviderEgressKeyClassAndCarrier(
	ctx context.Context,
	clientId server.Id,
	exitIp netip.Addr,
	egressClass string,
	classDatabaseBuildEpoch int64,
	carrier *ProviderEgressCarrier,
	observedAt time.Time,
) {
	keys := UniqueExitEgressKeys(exitIp)
	key := keys[0]
	var altKey []byte
	if 1 < len(keys) {
		altKey = keys[1]
	}
	if carrier == nil {
		carrier = &ProviderEgressCarrier{}
	}
	asnOrg := strings.ToValidUTF8(strings.TrimSpace(carrier.AsnOrg), "")
	if runes := []rune(asnOrg); providerEgressAsnOrgMaxLength < len(runes) {
		asnOrg = string(runes[:providerEgressAsnOrgMaxLength])
	}
	server.Db(ctx, func(conn server.PgConn) {
		server.RaisePgResult(conn.Exec(
			ctx,
			`
				UPDATE provider_egress_location
				SET
					egress_key_stable_count = CASE
						WHEN egress_key = ANY($9) OR egress_key_alt = ANY($9) THEN egress_key_stable_count + 1
						ELSE 1
					END,
					egress_key = $2,
					egress_key_alt = $10,
					egress_key_observed_at = $3,
					egress_class = $4,
					egress_class_epoch = $5,
					egress_class_observed_at = $3,
					egress_asn = $6,
					egress_asn_org = $7,
					egress_mobile = $8
				WHERE
					client_id = $1 AND
					(egress_key_observed_at IS NULL OR egress_key_observed_at < $3)
			`,
			clientId,
			key,
			observedAt.UTC(),
			egressClass,
			classDatabaseBuildEpoch,
			int64(carrier.Asn),
			asnOrg,
			carrier.Mobile,
			keys,
			altKey,
		))
	})
}

// The providers among clientIds that the residential lock admits now: a
// residential egress class observed since $2, and a rollup with neither ARIN
// flag. A provider without either row is not admitted.
const residentialExitClientIdsSql = `
	SELECT egress.client_id
	FROM provider_egress_location AS egress
	INNER JOIN network_client_location_reliability AS reliability ON
		reliability.client_id = egress.client_id
	WHERE
		egress.client_id = ANY($1::uuid[]) AND
		egress.egress_class = $3 AND
		$2 <= egress.egress_class_observed_at AND
		NOT reliability.arin_risk AND
		NOT reliability.arin_non_quality
`

// The read, injectable for tests of the callers.
var readResidentialExitClientIds = readResidentialExitClientIdsFromDb

func Testing_SetResidentialExitRead(read func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error)) func() {
	previous := readResidentialExitClientIds
	readResidentialExitClientIds = read
	return func() {
		readResidentialExitClientIds = previous
	}
}

// ResidentialExitClientIds is the lock's read: the ids among clientIds it
// admits at now. One read-only statement per batch, each by the two tables'
// primary keys and observing the caller's context; every error is returned,
// never raised.
func ResidentialExitClientIds(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
	return readResidentialExitClientIds(ctx, clientIds, now)
}

func readResidentialExitClientIdsFromDb(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
	settings := GetResidentialExitSettings()
	residentialClientIds := map[server.Id]bool{}
	uniqueClientIds := make([]server.Id, 0, len(clientIds))
	seenClientIds := make(map[server.Id]bool, len(clientIds))
	for _, clientId := range clientIds {
		if !seenClientIds[clientId] {
			seenClientIds[clientId] = true
			uniqueClientIds = append(uniqueClientIds, clientId)
		}
	}
	if len(uniqueClientIds) == 0 || settings.ClassMaxAge <= 0 {
		return residentialClientIds, nil
	}
	batchSize := max(1, settings.ReadBatchSize)
	minObservedAt := now.UTC().Add(-settings.ClassMaxAge)
	var returnErr error
	// a connection that cannot be acquired raises; it is the caller's error
	// all the same
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			for start := 0; start < len(uniqueClientIds); start += batchSize {
				batch := uniqueClientIds[start:min(start+batchSize, len(uniqueClientIds))]
				if err := ctx.Err(); err != nil {
					returnErr = err
					return
				}
				rows, err := conn.Query(ctx, residentialExitClientIdsSql, batch, minObservedAt, ProviderEgressClassResidential)
				if err != nil {
					returnErr = err
					return
				}
				func() {
					defer rows.Close()
					for rows.Next() {
						var clientId server.Id
						if err := rows.Scan(&clientId); err != nil {
							returnErr = err
							return
						}
						residentialClientIds[clientId] = true
					}
					returnErr = rows.Err()
				}()
				if returnErr != nil {
					return
				}
			}
		}, server.OptReadOnly(), server.OptNoRetry())
	}, func(err error) {
		returnErr = err
	})
	if returnErr != nil {
		return nil, returnErr
	}
	return residentialClientIds, nil
}

// dropFindProviders2ExitClassRefusals applies a request's exit class to its
// candidates: without one it returns them as they are. Under the residential
// lock it reads them once and returns those the lock admits, marking every
// other in refused, and in read when the caller keeps one, so the request
// leaves it out of every draw and does not read it again. The candidates'
// backing array is reused.
func dropFindProviders2ExitClassRefusals(
	ctx context.Context,
	exitClass string,
	candidateClientIds []server.Id,
	refused map[server.Id]bool,
	read map[server.Id]bool,
	now time.Time,
) ([]server.Id, error) {
	if exitClass == "" || len(candidateClientIds) == 0 {
		return candidateClientIds, nil
	}
	admitted, err := ResidentialExitClientIds(ctx, candidateClientIds, now)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(candidateClientIds, func(clientId server.Id) bool {
		if admitted[clientId] {
			return false
		}
		refused[clientId] = true
		if read != nil {
			read[clientId] = true
		}
		return true
	}), nil
}

// The supply check of a residential-locked create without unique_exit:
// whether the proxy's device can draw at least one exit of the class, from its
// location or, unless strict (ProxyDeviceState.StrictLocation), the region or
// country above it. Injectable for tests.
type ExitClassSupplySource func(clientSession *session.ClientSession, specs []*ProviderSpec, exitClass string, strict bool) (bool, error)

func findProvidersExitClassSupply(clientSession *session.ClientSession, specs []*ProviderSpec, exitClass string, strict bool) (bool, error) {
	var usLocationId *server.Id
	if locationId, ok := countryCodeLocationIds()["us"]; ok {
		usLocationId = &locationId
	}
	// one provider, drawn as the proxy's device draws: a hosted device
	// discovers without an address, so best available is the US, with the
	// Quality pool only for a network on UR Pro or an Embed plan, and from
	// modern providers only (FindProviders2ForLookup)
	result, err := FindProviders2(
		FindProviders2ForLookup(&FindProviders2Args{
			Specs:      uniqueExitDrawSpecs(specs, usLocationId),
			Count:      1,
			ForceCount: true,
			RankMode:   RankModeQuality,
			ExitClass:  exitClass,
			Strict:     strict,
		}, clientSession, FindProviders2LookupHosted),
		clientSession,
	)
	if err != nil {
		return false, err
	}
	return 0 < len(result.Providers), nil
}

var exitClassSupplySource ExitClassSupplySource = findProvidersExitClassSupply

func Testing_SetExitClassSupplySource(source ExitClassSupplySource) func() {
	previous := exitClassSupplySource
	exitClassSupplySource = source
	return func() {
		exitClassSupplySource = previous
	}
}

// The specs a locked proxy's device draws from: its location's, or the one
// provider a client-id location names.
func exitClassProviderSpecs(location *sdk.ConnectLocation) ([]*ProviderSpec, error) {
	if location != nil && location.ConnectLocationId != nil && location.ConnectLocationId.ClientId != nil {
		clientId := server.RequireIdFromBytes(location.ConnectLocationId.ClientId.Bytes())
		return []*ProviderSpec{{ClientId: &clientId}}, nil
	}
	return UniqueExitProviderSpecs(location)
}

// planExitClassCreate decides the exit options of a hosted proxy create
// without unique_exit, before anything is created (planUniqueExitCreate
// decides a unique-exit proxy's): exit_location_ids only with unique_exit, a
// known exit class, UR Pro for a lock, and at least one exit of the class
// where the proxy's device will draw. admitSearch counts the create toward the
// network's create rate before that supply search, and refuses it over the
// rate. So a refusal without supply spends the rate, as a create does, and any
// other refusal here spends nothing. Nil admits the create.
func planExitClassCreate(
	clientSession *session.ClientSession,
	proxyConfig *ProxyConfig,
	deviceState *ProxyDeviceState,
	admitSearch func() *AuthNetworkClientError,
) *AuthNetworkClientError {
	if 0 < len(proxyConfig.ExitLocationIds) {
		return &AuthNetworkClientError{
			Message: "exit_location_ids requires unique_exit.",
		}
	}
	if err := ValidateExitClass(proxyConfig.ExitClass); err != nil {
		return &AuthNetworkClientError{Message: err.Error()}
	}
	if proxyConfig.ExitClass == "" {
		return nil
	}
	networkId := clientSession.ByJwt.NetworkId
	if !IsProFresh(clientSession.Ctx, &networkId) {
		return &AuthNetworkClientError{
			UpgradeRequired: true,
			Message:         "Residential-only exits are a UR Pro feature. Upgrade to UR Pro to lock a proxy to residential exits.",
			agentMessage:    "The network's plan doesn't include residential-only exits. A person can add a plan at " + agentPlanUrl + ".",
		}
	}
	var location *sdk.ConnectLocation
	strict := false
	if deviceState != nil {
		location, strict = deviceState.Location, deviceState.StrictLocation
	}
	specs, err := exitClassProviderSpecs(location)
	if err != nil {
		return &AuthNetworkClientError{Message: err.Error()}
	}
	if refusal := admitSearch(); refusal != nil {
		return refusal
	}
	supplied, err := exitClassSupplySource(clientSession, specs, proxyConfig.ExitClass, strict)
	if err != nil {
		glog.Infof("[exitclass]supply for network %s: %s\n", networkId, err)
	}
	if !supplied {
		return &AuthNetworkClientError{
			NoResidentialSupply: true,
			Message:             "No residential exit is available in this location right now. Try another location, or try again later.",
		}
	}
	return nil
}

// The UR Pro check of FindProviders2ExitClassRefusal: the cached entitlement.
// Injectable for tests.
var findProviders2ExitClassPro = func(ctx context.Context, networkId server.Id) bool {
	return IsPro(ctx, &networkId)
}

func Testing_SetFindProviders2ExitClassPro(pro func(ctx context.Context, networkId server.Id) bool) func() {
	previous := findProviders2ExitClassPro
	findProviders2ExitClassPro = pro
	return func() {
		findProviders2ExitClassPro = previous
	}
}

// FindProviders2ExitClassRefusal is the refusal of `exit_class` on the http
// route, where the lock is a UR Pro feature: a caller whose network is not on
// UR Pro, or a request with no caller, is refused in auth-client's shape
// (upgrade_required, answered with HTTP 200). The route authenticates a
// request with exit_class (api/handlers), so its caller is the bearer of its
// credential. Nil admits the request. A value the server cannot enforce is left
// to FindProviders2, which refuses it with a 400: the value is checked before
// the plan, as auth-client checks it. Hosted devices discover in process
// (localclient), where the proxy's own lock sets the field, and are never
// asked this.
func FindProviders2ExitClassRefusal(clientSession *session.ClientSession, exitClass string) *FindProviders2Error {
	if exitClass == "" || ValidateExitClass(exitClass) != nil {
		return nil
	}
	if clientSession != nil && clientSession.ByJwt != nil && findProviders2ExitClassPro(clientSession.Ctx, clientSession.ByJwt.NetworkId) {
		return nil
	}
	return &FindProviders2Error{
		UpgradeRequired: true,
		Message: planRefusalMessage(
			clientSession,
			"Residential-only exits are a UR Pro feature. Upgrade to UR Pro to use exit_class.",
			"The network's plan doesn't include residential-only exits (exit_class). A person can add a plan at "+agentPlanUrl+".",
		),
	}
}
