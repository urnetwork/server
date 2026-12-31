package model

// Unique IP for a device (the connect drawer's Advanced panel, owner
// 2026-12-07: "Go ahead and fully implement on all apps"). A UR Pro device
// can hold a unique exit: one provider whose exit IP no other device and no
// unique-exit hosted proxy of its network holds at the same time.
//
// It is a unique-exit proxy's exit (proxy_unique_exit_model.go), keyed by
// the device's own client id where a proxy's is keyed by the proxy's: the
// same proxy_unique_exit and proxy_exit_assignment rows, the same partial
// unique index on (network, egress key), the same allocator and
// pins-per-provider cap, and the same sweeper, which moves (auto) or holds
// (manual) an exit that fails and releases the exit of a removed client.
//
// What differs from a hosted proxy:
//   - the device sets, reads, rotates and releases its own exit with its own
//     client token (/network/client-exit); a credential without a client is
//     refused;
//   - the device polls its exit (ClientExit.PollSeconds, the proxy device's
//     AssignmentPollInterval) and pins its connection to the provider. There
//     is no hosted device to repin: no proxy_device_config row has its id;
//   - nothing confirms the exit through the device's tunnel, so its
//     assignment stays pending, which every lane treats as live, and the
//     sweeper keeps it honest by the provider's liveness, its verdicts and
//     the egress probe's key;
//   - replace modes auto and manual only: strict needs the hosted device's
//     gate, which closes the proxy on an address it did not confirm;
//   - best available is kept as itself, never as the caller's country
//     (owner, 2026-12-10: a client that does not provide keeps no
//     location). A set and a rotate, which the device asks, draw it in the
//     caller's own country where best-available discovery draws from it
//     first, else the US, read from the live session; the sweeper, which no
//     caller asks, redraws it in the country of the exit it replaces. A row
//     the release before kept as its caller's country is left as it is after
//     the deploy while its live exit is in that country, and becomes plain
//     best available otherwise; the device's next set, which every connect
//     sends, restores a pick (ReplaceKeptExitCountries);
//   - each new exit, a first one or a move to another location or exit
//     class, counts toward the device's own limit
//     (UniqueExitSettings.ClientExitSetMinInterval, ClientExitSetsPerDay), so
//     releasing and setting again cannot cycle exits past the rotate limit.
//
// A device idle for TopLevelClientIdleExpiration is deactivated, and the
// sweeper releases its exit as it releases a removed proxy's.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Release reasons of a device's own requests. Neither is a failure: they
// spend no replacement cap.
const (
	// the device set another location or exit class
	ProxyExitReasonDeviceChange = "device_change"
	// the device turned unique IP off
	ProxyExitReasonDeviceRelease = "device_release"
)

// The prefixes of a device's set counts (reserveRotateCounts): the bucket's
// slot and the day's count, one redis key each.
const (
	clientExitSetBucketKeyPrefix = "upe-set"
	clientExitSetDayKeyPrefix    = "upe-setd"
)

type ClientExitArgs struct {
	// a country, region or city
	LocationId      *server.Id `json:"location_id,omitempty"`
	LocationGroupId *server.Id `json:"location_group_id,omitempty"`
	// "residential", or empty for any (ValidateExitClass)
	ExitClass string `json:"exit_class,omitempty"`
	// "auto", the default, or "manual"
	Replace string `json:"replace,omitempty"`
}

type ClientExitRotateArgs struct {
}

type ClientExitReleaseArgs struct {
}

type ClientExitResult struct {
	// absent when the device has no unique exit
	Exit  *ClientExit      `json:"exit,omitempty"`
	Error *ClientExitError `json:"error,omitempty"`
}

// A device's unique exit, as the device reads it. There is deliberately no
// address: providers' IPs are not published.
type ClientExit struct {
	// opaque and stable while the device keeps one exit
	ExitId server.Id `json:"exit_id"`
	// the provider the device pins its connection to
	ProviderClientId server.Id `json:"provider_client_id"`
	CountryCode      string    `json:"country_code,omitempty"`
	Region           string    `json:"region,omitempty"`
	City             string    `json:"city,omitempty"`
	ExitSince        time.Time `json:"exit_since"`
	// assigned, replacing or no_supply (proxyExitApiState)
	State       string `json:"state"`
	StateReason string `json:"state_reason,omitempty"`
	ReplaceMode string `json:"replace_mode"`
	ExitClass   string `json:"exit_class,omitempty"`
	// what the exit is drawn from; neither for best available
	LocationId      *server.Id `json:"location_id,omitempty"`
	LocationGroupId *server.Id `json:"location_group_id,omitempty"`
	// how often the device reads its exit
	PollSeconds int `json:"poll_seconds"`
}

type ClientExitError struct {
	Message         string `json:"message"`
	UpgradeRequired bool   `json:"upgrade_required,omitempty"`
	NoUniqueSupply  bool   `json:"no_unique_supply,omitempty"`
	RateLimited     bool   `json:"rate_limited,omitempty"`
}

var errClientExitNeedsClient = errors.New("400 A device's unique exit is read and set with the device's own client token.")

// The UR Pro check of the client-exit routes: fresh, from the source of
// truth, before an exit is set, and the cached entitlement on every other
// call. Injectable for tests.
var clientExitPro = func(ctx context.Context, networkId server.Id, fresh bool) bool {
	if fresh {
		return IsProFresh(ctx, &networkId)
	}
	return IsPro(ctx, &networkId)
}

func Testing_SetClientExitPro(pro func(ctx context.Context, networkId server.Id, fresh bool) bool) func() {
	previous := clientExitPro
	clientExitPro = pro
	return func() {
		clientExitPro = previous
	}
}

// The device a client-exit call is for: the client of the caller's token.
func clientExitCaller(clientSession *session.ClientSession) (networkId server.Id, clientId server.Id, err error) {
	if clientSession == nil || clientSession.ByJwt == nil || clientSession.ByJwt.ClientId == nil {
		err = errClientExitNeedsClient
		return
	}
	return clientSession.ByJwt.NetworkId, *clientSession.ByJwt.ClientId, nil
}

func clientExitUpgradeRequired(clientSession *session.ClientSession) *ClientExitResult {
	return &ClientExitResult{
		Error: &ClientExitError{
			UpgradeRequired: true,
			Message: planRefusalMessage(
				clientSession,
				"A unique exit IP is a UR Pro feature. Upgrade to UR Pro to use an exit IP no other device on your account shares.",
				"The network's plan doesn't include a unique exit IP. A person can add a plan at "+agentPlanUrl+".",
			),
		},
	}
}

func clientExitInactive() *ClientExitResult {
	return &ClientExitResult{
		Error: &ClientExitError{Message: "This device is no longer active. Sign in again."},
	}
}

// clientExitSpecs is what a device's exit is drawn from, as it is kept: its
// location or group, or best available as itself, never the caller's
// country. A location whose row was merged away is kept as the one it was
// merged into, and one that names no location is a 400.
func clientExitSpecs(ctx context.Context, args *ClientExitArgs) ([]*ProviderSpec, error) {
	switch {
	case args.LocationId != nil:
		location := GetLocation(ctx, *args.LocationId)
		if location == nil {
			return nil, errors.New("400 location_id names no location.")
		}
		return []*ProviderSpec{{LocationId: &location.LocationId}}, nil
	case args.LocationGroupId != nil:
		locationGroupId := *args.LocationGroupId
		return []*ProviderSpec{{LocationGroupId: &locationGroupId}}, nil
	}
	return []*ProviderSpec{{BestAvailable: true}}, nil
}

// Whether a device's specs are best available, as it is kept.
func clientExitBestAvailable(specs []*ProviderSpec) bool {
	return len(specs) == 1 &&
		specs[0] != nil &&
		specs[0].BestAvailable &&
		specs[0].LocationId == nil &&
		specs[0].LocationGroupId == nil &&
		specs[0].ClientId == nil
}

// The specs a device's exit is drawn from while the device asks (a set, a
// rotate): best available in the caller's own country where best-available
// discovery draws from it first, else the US, read from the live session and
// never kept. Every other spec is drawn as it is kept.
func clientExitDrawSpecs(specs []*ProviderSpec, clientSession *session.ClientSession) []*ProviderSpec {
	if !clientExitBestAvailable(specs) {
		return specs
	}
	callerCountryCode := ""
	if clientIp, _, err := clientSession.ParseClientIpPort(); err == nil {
		if ipInfo, err := server.GetIpInfo(clientIp); err == nil {
			callerCountryCode = ipInfo.CountryCode
		}
	}
	bestAvailable := newFindProviders2BestAvailable(
		specs,
		callerCountryCode,
		countryCodeLocationIds(),
		bestAvailableUsCountries,
	)
	if bestAvailable == nil {
		// no US location: the draw reads best available as it is
		return specs
	}
	drawSpecs := []*ProviderSpec{}
	for locationId := range bestAvailable.firstLocationIds(map[server.Id]bool{bestAvailable.usLocationId: true}) {
		drawSpecs = append(drawSpecs, &ProviderSpec{LocationId: &locationId})
	}
	return drawSpecs
}

// The specs a device's row is read as while the device asks (a set's
// comparison, a rotate's draw): as kept, or for a row the first version of
// ReplaceKeptExitCountries rewrote to best available placed by its exit's
// country (SpecsInExitCountry; the rewrite marks none now), the country of
// its live exit, until the device's next set rewrites it. Without a live
// exit, or for an exit whose country has no location, best available as
// kept.
func clientExitKeptSpecs(config *proxyUniqueExitConfig, current *proxyExitAssignment) []*ProviderSpec {
	if !config.SpecsInExitCountry || current == nil {
		return config.Specs
	}
	return uniqueExitSpecsInCountryOf(config.Specs, current.CountryCode, countryCodeLocationIds())
}

// Whether a set keeps the device's exit. Best available keeps it while the
// exit is in the country the set draws in now (drawSpecs), the exit's own
// place, a provider's, so a device in another country gets a new exit there;
// an exit whose country is not known is kept. A row kept before best
// available was kept as itself holds the country it was drawn in as its
// specs, and one the first version of the rewrite marked is read as its
// exit's country (clientExitKeptSpecs). Every other set keeps the exit for
// the same specs.
func sameClientExitDraw(kept []*ProviderSpec, specs []*ProviderSpec, drawSpecs []*ProviderSpec, current *proxyExitAssignment) bool {
	if !clientExitBestAvailable(specs) {
		return sameClientExitSpecs(kept, specs)
	}
	if !clientExitBestAvailable(kept) {
		return sameClientExitSpecs(kept, drawSpecs)
	}
	if clientExitBestAvailable(drawSpecs) {
		// no US location: best available is drawn as itself
		return true
	}
	exitCountryLocationId, ok := countryCodeLocationIds()[strings.ToLower(strings.TrimSpace(current.CountryCode))]
	if !ok {
		return true
	}
	return sameClientExitSpecs(drawSpecs, []*ProviderSpec{{LocationId: &exitCountryLocationId}})
}

// Whether two spec lists draw from the same place, as they are stored.
func sameClientExitSpecs(a []*ProviderSpec, b []*ProviderSpec) bool {
	aJson, err := json.Marshal(a)
	server.Raise(err)
	bJson, err := json.Marshal(b)
	server.Raise(err)
	return bytes.Equal(aJson, bJson)
}

// The device's unique-exit row and its live assignment, in one statement: the
// assignment by the partial unique index of a proxy's unreleased assignment.
const clientExitSql = `
	SELECT
		config.network_id,
		config.replace_mode,
		config.specs_json,
		config.specs_in_exit_country,
		config.exit_class,
		config.state,
		config.state_reason,
		assignment.assignment_id,
		assignment.provider_client_id,
		assignment.state,
		assignment.location_id,
		assignment.country_code,
		assignment.assigned_at,
		assignment.failing_reason
	FROM proxy_unique_exit AS config
	INNER JOIN proxy_exit_assignment AS assignment ON
		assignment.proxy_client_id = config.proxy_client_id AND
		assignment.state IN ('pending', 'active', 'replacing')
	WHERE config.proxy_client_id = $1
`

// The device's exit as it reads it, or nil without one. One statement, which
// the device's poll repeats every PollSeconds; the place's names come from the
// process's location directory (clientExitPlace). A row that kept its
// caller's country reads as its exit's country, the country it kept, until
// the device's next set rewrites it (clientExitKeptSpecs).
func getClientExit(ctx context.Context, networkId server.Id, clientId server.Id) *ClientExit {
	var exit *ClientExit
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, clientExitSql, clientId)
		server.WithPgResult(result, err, func() {
			if !result.Next() {
				return
			}
			var configNetworkId server.Id
			var specsJson string
			var specsInExitCountry bool
			var configState, configStateReason, assignmentState, failingReason string
			var locationId *server.Id
			read := &ClientExit{}
			server.Raise(result.Scan(
				&configNetworkId,
				&read.ReplaceMode,
				&specsJson,
				&specsInExitCountry,
				&read.ExitClass,
				&configState,
				&configStateReason,
				&read.ExitId,
				&read.ProviderClientId,
				&assignmentState,
				&locationId,
				&read.CountryCode,
				&read.ExitSince,
				&failingReason,
			))
			if configNetworkId != networkId {
				return
			}
			read.State, read.StateReason = proxyExitApiState(read.ReplaceMode, configState, configStateReason, assignmentState, failingReason)
			specs := []*ProviderSpec{}
			if err := json.Unmarshal([]byte(specsJson), &specs); err == nil && len(specs) == 1 {
				read.LocationId = specs[0].LocationId
				read.LocationGroupId = specs[0].LocationGroupId
			}
			if specsInExitCountry && read.LocationId == nil && read.LocationGroupId == nil {
				if exitCountryLocationId, ok := countryCodeLocationIds()[strings.ToLower(strings.TrimSpace(read.CountryCode))]; ok {
					read.LocationId = &exitCountryLocationId
				}
			}
			if locationId != nil {
				read.City, read.Region = clientExitPlace(ctx, *locationId)
			}
			exit = read
		})
	})
	if exit != nil {
		exit.PollSeconds = max(1, int(GetUniqueExitSettings().AssignmentPollInterval/time.Second))
	}
	return exit
}

// The city and region names of an exit's location: from the process's
// location directory, or the database for a location the directory does not
// hold yet, and before it loads.
func clientExitPlace(ctx context.Context, locationId server.Id) (city string, region string) {
	snapshot := currentLocationDirectory.snapshot.Load()
	var entry *locationDirectoryEntry
	if snapshot != nil {
		entry = snapshot.entries[locationId]
	}
	if entry != nil {
		switch entry.LocationType {
		case LocationTypeCity:
			city = entry.Name
			if entry.RegionLocationId != nil {
				if regionEntry, ok := snapshot.entries[*entry.RegionLocationId]; ok {
					region = regionEntry.Name
				}
			}
		case LocationTypeRegion:
			region = entry.Name
		}
		return
	}
	if location, ok := GetLocations(ctx, []server.Id{locationId})[locationId]; ok && location != nil {
		return location.City, location.Region
	}
	return
}

// SetClientExit gives the calling device a unique exit, or returns the one it
// holds for the same location and exit class with its replace mode updated.
// Another location or exit class moves it to a new unique exit there, and a
// device that cannot get one keeps its exit. Every new exit counts toward the
// device's set limit.
func SetClientExit(args *ClientExitArgs, clientSession *session.ClientSession) (*ClientExitResult, error) {
	networkId, clientId, err := clientExitCaller(clientSession)
	if err != nil {
		return nil, err
	}
	ctx := clientSession.Ctx
	if args == nil {
		args = &ClientExitArgs{}
	}
	if args.LocationId != nil && args.LocationGroupId != nil {
		return nil, errors.New("400 Give location_id or location_group_id, not both.")
	}
	replaceMode := args.Replace
	switch replaceMode {
	case "":
		replaceMode = UniqueExitReplaceAuto
	case UniqueExitReplaceAuto, UniqueExitReplaceManual:
	default:
		return nil, errors.New(`400 replace must be "auto" or "manual".`)
	}
	if err := ValidateExitClass(args.ExitClass); err != nil {
		return nil, fmt.Errorf("400 %w", err)
	}
	if !clientExitPro(ctx, networkId, true) {
		return clientExitUpgradeRequired(clientSession), nil
	}
	if !uniqueExitProxyActive(ctx, clientId, networkId) {
		return clientExitInactive(), nil
	}
	specs, err := clientExitSpecs(ctx, args)
	if err != nil {
		return nil, err
	}
	// best available is drawn where the caller is now, and kept as itself
	drawSpecs := clientExitDrawSpecs(specs, clientSession)
	settings := GetUniqueExitSettings()
	now := uniqueExitRotateNow()

	config := loadProxyUniqueExitConfigs(ctx, []server.Id{clientId})[clientId]
	var current *proxyExitAssignment
	if config != nil && config.NetworkId == networkId {
		current = loadLiveProxyExitAssignment(ctx, clientId)
		// a place that was merged since it was kept is the one this set names
		config.Specs = getKeptLocationSpecs(ctx, config.Specs)
	}
	if current != nil && config.ExitClass == args.ExitClass && sameClientExitDraw(clientExitKeptSpecs(config, current), specs, drawSpecs, current) {
		if config.ReplaceMode != replaceMode || config.SpecsInExitCountry || !sameClientExitSpecs(config.Specs, specs) {
			// the same exit, held or moved by the new mode from its next
			// failure, with its specs kept as this set gives them: a row kept
			// before best available was kept as itself, or rewritten from
			// it, is best available or the picked place now
			specsJson, err := json.Marshal(specs)
			server.Raise(err)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`UPDATE proxy_unique_exit SET replace_mode = $2, specs_json = $3, specs_in_exit_country = false, update_time = $4 WHERE proxy_client_id = $1`,
					clientId,
					replaceMode,
					string(specsJson),
					now.UTC(),
				))
			})
		}
		return &ClientExitResult{Exit: getClientExit(ctx, networkId, clientId)}, nil
	}

	keep := func(clientExitError *ClientExitError) *ClientExitResult {
		return &ClientExitResult{
			Exit:  getClientExit(ctx, networkId, clientId),
			Error: clientExitError,
		}
	}
	reservation, allowed := reserveRotateCounts(
		ctx,
		clientExitSetBucketKeyPrefix,
		clientExitSetDayKeyPrefix,
		clientId,
		now,
		settings.ClientExitSetMinInterval,
		settings.ClientExitSetsPerDay,
	)
	if !allowed {
		return keep(&ClientExitError{
			RateLimited: true,
			Message:     fmt.Sprintf("A device can take a new unique exit once every %d seconds and %d times a day.", int(settings.ClientExitSetMinInterval/time.Second), settings.ClientExitSetsPerDay),
		}), nil
	}
	set := false
	defer func() {
		if !set {
			// only new exits count: a set that pinned nothing gives back its
			// reservation
			reservation.release(ctx)
		}
	}()

	exclude := recentlyReleasedProviderIds(ctx, clientId, now.Add(-settings.ReleasedProviderExclusion))
	if current != nil {
		exclude = append(exclude, current.ProviderClientId)
	}
	candidates, err := drawUniqueExitCandidates(ctx, clientSession, networkId, drawSpecs, exclude, args.ExitClass, settings, now, 16)
	if err != nil {
		glog.Infof("[upe]draw for device %s: %s\n", clientId, err)
	}
	noSupply := func() *ClientExitResult {
		countUniqueExitNoSupply(ctx, drawSpecs)
		message := uniqueExitNoSupplyError(args.ExitClass).Message
		if current != nil {
			message += " The device keeps its current exit."
		}
		return keep(&ClientExitError{NoUniqueSupply: true, Message: message})
	}
	if len(candidates) == 0 {
		return noSupply(), nil
	}

	var next *proxyExitAssignment
	removed := false
	server.Tx(ctx, func(tx server.PgTx) {
		next = nil
		removed = false
		// a device removed since it was read gets no exit
		if !lockActiveUniqueExitProxyInTx(ctx, tx, clientId, networkId) {
			removed = true
			return
		}
		live := loadLiveProxyExitAssignmentInTx(ctx, tx, clientId)
		switch {
		case live == nil && current != nil, live != nil && (current == nil || live.AssignmentId != current.AssignmentId):
			// another writer set, moved or released the exit first
			return
		case live != nil:
			// the current key stays the device's until the new exit commits,
			// so a set that finds every candidate taken can put it back
			if !tryLockUniqueExitKeyInTx(ctx, tx, live.NetworkId, live.EgressKey) {
				return
			}
			if !releaseProxyExitAssignmentInTx(ctx, tx, live, ProxyExitReasonDeviceChange, now) {
				return
			}
		}
		next = insertProxyExitAssignmentInTx(ctx, tx, networkId, clientId, candidates, settings, now)
		if next == nil {
			if live != nil {
				// every candidate was taken meanwhile: the device keeps its
				// exit, as it was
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
			}
			return
		}
		insertProxyUniqueExitInTx(ctx, tx, clientId, networkId, replaceMode, specs, args.ExitClass, now)
	})
	switch {
	case removed:
		return clientExitInactive(), nil
	case next == nil:
		// another set, a rotate or the sweeper moved the exit first, or every
		// candidate was taken meanwhile: a new exit is the other writer's,
		// and the device takes it as it is
		if exit := getClientExit(ctx, networkId, clientId); exit != nil && (current == nil || exit.ExitId != current.AssignmentId) {
			return &ClientExitResult{Exit: exit}, nil
		}
		return noSupply(), nil
	}
	set = true
	if current != nil {
		observeProxyExitLifetime(current, now)
	}
	return &ClientExitResult{Exit: getClientExit(ctx, networkId, clientId)}, nil
}

// GetClientExit reads the calling device's exit: absent without one, and a
// refusal to a network no longer on UR Pro, which hides the exit.
func GetClientExit(clientSession *session.ClientSession) (*ClientExitResult, error) {
	networkId, clientId, err := clientExitCaller(clientSession)
	if err != nil {
		return nil, err
	}
	if !clientExitPro(clientSession.Ctx, networkId, false) {
		return clientExitUpgradeRequired(clientSession), nil
	}
	return &ClientExitResult{Exit: getClientExit(clientSession.Ctx, networkId, clientId)}, nil
}

// RotateClientExit moves the calling device's exit to a new unique exit in
// its location, with its exit class, and not one it left within
// ReleasedProviderExclusion: the hosted proxy's rotate, with its limits
// (RotateMinInterval, RotatesPerDay), for the device's own exit.
func RotateClientExit(args *ClientExitRotateArgs, clientSession *session.ClientSession) (*ClientExitResult, error) {
	networkId, clientId, err := clientExitCaller(clientSession)
	if err != nil {
		return nil, err
	}
	ctx := clientSession.Ctx
	if !clientExitPro(ctx, networkId, false) {
		return clientExitUpgradeRequired(clientSession), nil
	}
	noExit := &ClientExitResult{
		Error: &ClientExitError{Message: "This device has no unique exit."},
	}
	config := loadProxyUniqueExitConfigs(ctx, []server.Id{clientId})[clientId]
	if config == nil || config.NetworkId != networkId {
		return noExit, nil
	}
	if !uniqueExitProxyActive(ctx, clientId, networkId) {
		return clientExitInactive(), nil
	}
	current := loadLiveProxyExitAssignment(ctx, clientId)
	if current == nil {
		return noExit, nil
	}
	settings := GetUniqueExitSettings()
	now := uniqueExitRotateNow()
	keep := func(clientExitError *ClientExitError) *ClientExitResult {
		return &ClientExitResult{
			Exit:  getClientExit(ctx, networkId, clientId),
			Error: clientExitError,
		}
	}
	reservation, allowed := reserveRotate(ctx, clientId, now, settings)
	if !allowed {
		return keep(&ClientExitError{
			RateLimited: true,
			Message:     fmt.Sprintf("A device's unique exit can be rotated once a minute and %d times a day.", settings.RotatesPerDay),
		}), nil
	}
	rotated := false
	defer func() {
		if !rotated {
			reservation.release(ctx)
		}
	}()
	// best available is drawn where the caller is now, never kept; a row
	// that kept its caller's country, in its exit's
	drawConfig := *config
	drawConfig.Specs = clientExitDrawSpecs(clientExitKeptSpecs(config, current), clientSession)
	next, removed := replaceProxyExit(ctx, clientSession, &drawConfig, current, ProxyExitReasonRotate, proxyExitMoveRotate, settings, now)
	switch {
	case removed:
		return clientExitInactive(), nil
	case next == nil:
		return keep(&ClientExitError{
			NoUniqueSupply: true,
			Message:        "No other unique exit IP is available in this location right now. The device keeps its current exit.",
		}), nil
	}
	rotated = true
	return &ClientExitResult{Exit: getClientExit(ctx, networkId, clientId)}, nil
}

// ReleaseClientExit ends the calling device's exit and its unique-exit row:
// unique IP is off. Allowed without UR Pro; a device without an exit is
// answered the same.
func ReleaseClientExit(args *ClientExitReleaseArgs, clientSession *session.ClientSession) (*ClientExitResult, error) {
	networkId, clientId, err := clientExitCaller(clientSession)
	if err != nil {
		return nil, err
	}
	ctx := clientSession.Ctx
	now := uniqueExitRotateNow()
	var released *proxyExitAssignment
	server.Tx(ctx, func(tx server.PgTx) {
		released = nil
		live := loadLiveProxyExitAssignmentInTx(ctx, tx, clientId)
		if live != nil && live.NetworkId == networkId && releaseProxyExitAssignmentInTx(ctx, tx, live, ProxyExitReasonDeviceRelease, now) {
			released = live
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM proxy_unique_exit WHERE proxy_client_id = $1 AND network_id = $2`,
			clientId,
			networkId,
		))
	})
	if released != nil {
		observeProxyExitLifetime(released, now)
	}
	return &ClientExitResult{}, nil
}
