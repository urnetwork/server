package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// onboardingPostPrimaryTimeout matches the existing finite post-commit
// projection budget used by model.clockTransferPost. Onboarding writes are
// optional, but once their primary account/client operation succeeds they
// must not be discarded merely because the request context ends. The bound
// prevents a stalled dependency from retaining the request goroutine
// indefinitely.
const onboardingPostPrimaryTimeout = 10 * time.Second

// AuthNetworkClient keeps ordinary client creation in the model while owning
// the deployment-configured post-allocation verify feed. The model cannot
// resolve verify.yml without coupling protocol configuration into generic
// client persistence.
func AuthNetworkClient(
	authClient *model.AuthNetworkClientArgs,
	clientSession *session.ClientSession,
) (*model.AuthNetworkClientResult, error) {
	return authNetworkClient(authClient, clientSession, model.AuthNetworkClient)
}

// Hosted child mint keeps the controller's existing configuration and post
// behavior while the model validates live parent state in its transaction.
func AuthNetworkClientFromParent(authClient *model.AuthNetworkClientArgs, clientSession *session.ClientSession) (*model.AuthNetworkClientResult, error) {
	return authNetworkClient(authClient, clientSession, model.AuthNetworkClientFromParent)
}

// The supplied model entry point owns validation and the durable allocation.
func authNetworkClient(
	authClient *model.AuthNetworkClientArgs,
	clientSession *session.ClientSession,
	authenticate func(*model.AuthNetworkClientArgs, *session.ClientSession) (*model.AuthNetworkClientResult, error),
) (*model.AuthNetworkClientResult, error) {
	var verifySettings *model.VerifySettings
	if StEnabled() {
		// Validate the enabled subsystem's required vault/config before the
		// model commits a proxy allocation. A missing verify.yml must not turn
		// into a post-commit 500 with an ownerless allocation.
		verifySettings = VerifySettings()
	}
	result, err := authenticate(authClient, clientSession)
	if err == nil && result != nil && result.ClientId != nil && clientSession.ByJwt != nil {
		recordAuthNetworkClientOnboarding(authClient, clientSession)
	}
	if err == nil && result != nil && result.Error != nil && result.Error.UpgradeRequired && clientSession.ByJwt != nil {
		// a free account that pays with gamma is upgraded to Pro at its
		// client limit (gamma_auto.go); the refusal itself is unchanged
		go gammaNoteSeatDemand(clientSession.ByJwt.NetworkId)
	}
	if err != nil || result == nil || verifySettings == nil || result.ClientId == nil || result.ProxyConfigResult == nil || result.ProxyConfigResult.WgConfig == nil {
		return result, err
	}
	feedAuthNetworkClientVerifyEgress(clientSession.Ctx, result, verifySettings)
	return result, nil
}

// recordAuthNetworkClientOnboarding runs only after AuthNetworkClient has
// committed its primary client creation. Derived window identities are
// transport maintenance, not a device opening the app. Only top-level device
// auth enters the optional, finitely bounded post-commit persistence phase.
func recordAuthNetworkClientOnboarding(
	authClient *model.AuthNetworkClientArgs,
	clientSession *session.ClientSession,
) {
	if authClient.SourceClientId != nil {
		return
	}
	runPostPrimaryOnboarding(clientSession, func(postSession *session.ClientSession) {
		networkId := clientSession.ByJwt.NetworkId

		// onboarding attribution: an app open that follows a campaign landing
		// click within 48h (one cheap query, never fails the caller)
		AttributeAppOpen(postSession, networkId)
		// the device's zone, languages and app build, kept for every campaign
		// email whatever the onboarding state (one row read, and a write only
		// when something changed or a day has passed)
		RecordNetworkMailContext(
			postSession,
			networkId,
			authClient.TimeZone,
			authClient.Locales,
			authClient.Locale,
			authClient.DeviceSpec,
		)
		// the device path of campaign enrollment: a network without an email
		// login enters on its first device (one row lookup per auth-client)
		EnrollNetworkOnboarding(postSession, networkId, "", true)
		// the device's locale and platform render the onboarding campaign's
		// emails (its zone, kept above, places them)
		RecordOnboardingClientContext(
			postSession,
			networkId,
			authClient.Locale,
			authClient.DeviceSpec,
		)
	})
}

func runPostPrimaryOnboarding(
	clientSession *session.ClientSession,
	callback func(*session.ClientSession),
) {
	postSession, cancel := newPostPrimaryOnboardingSession(clientSession)
	defer cancel()
	callback(postSession)
}

func newPostPrimaryOnboardingSession(
	clientSession *session.ClientSession,
) (*session.ClientSession, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(
		context.WithoutCancel(clientSession.Ctx),
		onboardingPostPrimaryTimeout,
	)
	postSession := *clientSession
	postSession.Ctx = ctx
	postSession.Cancel = cancel
	return &postSession, cancel
}

// Runs after the model committed the client and its proxy. The
// RefreshVerifyProxyEgress task re-feeds every live allocation each
// EgressRefreshInterval, so a failed feed only delays the egress index: it is
// logged, and the call still returns the committed client. Failing the call
// here would hand out no credentials for a proxy that stays allocated.
func feedAuthNetworkClientVerifyEgress(
	ctx context.Context,
	result *model.AuthNetworkClientResult,
	settings *model.VerifySettings,
) {
	if result == nil || result.ClientId == nil || result.ProxyConfigResult == nil || result.ProxyConfigResult.WgConfig == nil || settings == nil {
		return
	}
	server.HandleError(func() {
		model.FeedVerifyEgress(
			ctx,
			*result.ClientId,
			result.ProxyConfigResult.WgConfig.ClientIpv4,
			settings,
		)
	})
}

// CreateProxyWgConfig makes a hosted proxy a new WireGuard config
// (model.CreateProxyWgConfig) and feeds the proxy's new tunnel address to the
// verify egress, as the create of a proxy does. The address before it ages out.
func CreateProxyWgConfig(
	args *model.ProxyWgConfigArgs,
	clientSession *session.ClientSession,
) (*model.ProxyWgConfigResult, error) {
	var verifySettings *model.VerifySettings
	if StEnabled() {
		// validated before the model commits, as for a create
		verifySettings = VerifySettings()
	}
	result, err := model.CreateProxyWgConfig(args, clientSession, model.DefaultProxyWgSettings())
	if err != nil || result == nil || result.WgConfig == nil || verifySettings == nil {
		return result, err
	}
	server.HandleError(func() {
		model.FeedVerifyEgress(
			clientSession.Ctx,
			args.ClientId,
			result.WgConfig.ClientIpv4,
			verifySettings,
		)
	})
	return result, nil
}

// The download commits with its rotation. A refusal must also still own its
// claim, since a repeat could have taken it over and issued a profile.
func CreateProxyOpenVpnProfile(
	args *model.ProxyOpenVpnProfileArgs,
	clientSession *session.ClientSession,
) (*model.ProxyOpenVpnProfileResult, error) {
	ctx := clientSession.Ctx
	settings := model.DefaultProxyOpenVpnSettings()
	if _, keyed := router.IdempotencyProviderKey(ctx); !keyed {
		return model.CreateProxyOpenVpnProfile(args, clientSession, settings)
	}
	record := func(tx server.PgTx, result *model.ProxyOpenVpnProfileResult) {
		body, err := json.Marshal(result)
		server.Raise(err)
		if !router.IdempotencyRecordInTx(ctx, tx, http.StatusOK, body) {
			server.Raise(errors.New("another request took over the OpenVPN profile's idempotency key"))
		}
	}
	result, err := model.CreateProxyOpenVpnProfileWithRecord(args, clientSession, settings, record)
	if err == nil && result.Error != nil {
		server.Tx(ctx, func(tx server.PgTx) { record(tx, result) })
	}
	return result, err
}

// ConnectNetworkClient records a legacy, family-agnostic connection (intent
// 0). Family-pinned transports use ConnectNetworkClientWithIpFamily.
func ConnectNetworkClient(
	ctx context.Context,
	clientId server.Id,
	clientAddress string,
	handlerId server.Id,
	retryLocationTimeout time.Duration,
) (connectionId server.Id, clientAddressHash [32]byte, err error) {
	return ConnectNetworkClientWithIpFamily(ctx, clientId, clientAddress, handlerId, retryLocationTimeout, 0)
}

// Keys a test-only replacement for the connection location writer.
type connectionLocationWriterKey struct{}

// Returns a context whose ConnectNetworkClientWithOptions and
// RecordConnectionAddress call writer in place of SetConnectionLocation, for
// the first attempt and every retry, with the connection's context, id and ip.
// Production contexts never carry one, and a context without one costs one
// lookup per connection. Tests only.
func Testing_WithConnectionLocationWriter(
	ctx context.Context,
	writer func(ctx context.Context, connectionId server.Id, clientIp string) error,
) context.Context {
	return context.WithValue(ctx, connectionLocationWriterKey{}, writer)
}

// ConnectNetworkClientWithIpFamily is ConnectNetworkClient with the address
// family the transport declared it intends to prove (0, 4 or 6; see
// model.ConnectionProvenIpFamily). It records and locates the connection as a
// provider's; a transport connects through ConnectNetworkClientWithOptions.
func ConnectNetworkClientWithIpFamily(
	ctx context.Context,
	clientId server.Id,
	clientAddress string,
	handlerId server.Id,
	retryLocationTimeout time.Duration,
	ipFamilyIntent int,
	authenticatedNetworkIds ...server.Id,
) (connectionId server.Id, clientAddressHash [32]byte, err error) {
	return ConnectNetworkClientWithOptions(
		ctx,
		clientId,
		clientAddress,
		handlerId,
		retryLocationTimeout,
		&model.ConnectNetworkClientOptions{
			IpFamilyIntent:          ipFamilyIntent,
			Providing:               true,
			AuthenticatedNetworkIds: authenticatedNetworkIds,
		},
	)
}

// ConnectNetworkClientWithOptions records a connection
// (model.ConnectNetworkClientWithOptions) and, for a client that provides as
// it connects, locates it. A client that does not provide is not located: the
// server keeps no address data for it (owner, 2026-12-10), and
// RecordConnectionAddress locates its connection once it provides.
// clientAddressHash is for the caller to hold in memory.
func ConnectNetworkClientWithOptions(
	ctx context.Context,
	clientId server.Id,
	clientAddress string,
	handlerId server.Id,
	retryLocationTimeout time.Duration,
	options *model.ConnectNetworkClientOptions,
) (connectionId server.Id, clientAddressHash [32]byte, err error) {
	var clientIp string
	connectionId, clientIp, clientAddressHash, err = model.ConnectNetworkClientWithOptions(ctx, clientId, clientAddress, handlerId, options)
	if err != nil {
		return
	}
	if options.Providing {
		locateConnection(ctx, connectionId, clientIp, retryLocationTimeout)
	}
	return
}

// RecordConnectionAddress records the address facts of a live connection whose
// client began providing, from the address its transport holds in memory
// (model.RecordConnectionAddress), then locates it, as a connection that
// provides as it connects is located, so the new provider is found without
// reconnecting. recorded is false for a row no longer connected, which is
// neither recorded nor located. model.ClearConnectionAddress is the reverse.
func RecordConnectionAddress(
	ctx context.Context,
	connectionId server.Id,
	clientAddress string,
	ipFamilyIntent int,
	retryLocationTimeout time.Duration,
) (recorded bool, err error) {
	recorded, err = model.RecordConnectionAddress(ctx, connectionId, clientAddress, ipFamilyIntent)
	if err != nil || !recorded {
		return
	}
	// model.RecordConnectionAddress split the address
	clientIp, _, _ := server.SplitClientAddress(clientAddress)
	locateConnection(ctx, connectionId, clientIp, retryLocationTimeout)
	return
}

// Locates a connection whose row records its address, retrying in the
// background each retryLocationTimeout until the location is stored, the
// context ends, or the row no longer records an address
// (model.ErrConnectionAddressNotRecorded: its client stopped providing).
func locateConnection(
	ctx context.Context,
	connectionId server.Id,
	clientIp string,
	retryLocationTimeout time.Duration,
) {
	setLocation := SetConnectionLocation
	if writer, ok := ctx.Value(connectionLocationWriterKey{}).(func(context.Context, server.Id, string) error); ok {
		setLocation = writer
	}

	// The row has committed, and the caller can disconnect it only once this
	// returns its id. So the first attempt must not raise past here: a raise (a
	// database error, or the transport canceled while a write waits for a pool
	// connection) is that attempt's error, and the retry below owns the
	// location as it owns a returned error. A canceled transport ends the retry
	// at once.
	locationErr := server.HandleError1(
		func() error {
			return setLocation(ctx, connectionId, clientIp)
		},
		func(err error) error {
			return err
		},
	)
	if locationErr != nil && !errors.Is(locationErr, model.ErrConnectionAddressNotRecorded) && 0 < retryLocationTimeout {
		// keep the client ip in memory and do not persist to task, etc
		// the retry remains active as long as the context (which should be the connection context)
		go server.HandleError(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(retryLocationTimeout):
				}

				locationErr := setLocation(ctx, connectionId, clientIp)
				if locationErr == nil || errors.Is(locationErr, model.ErrConnectionAddressNotRecorded) {
					return
				}
			}
		})
	}
}

// FIXME store the result in a db by client address hash
// FIXME the client ip should be in memory only, never persisted
// FIXME consider using dbip+a latency test for quality metrics

// freshProviderEgressLocationForConnection is
// model.GetFreshProviderEgressLocationForConnection made non-fatal: on any
// failure it logs and returns nil, which the caller reads as "no probed
// location" and falls through to the mmdb lookup.
//
// See the block comment in SetConnectionLocation for why nothing here may be
// allowed to panic out.
func freshProviderEgressLocationForConnection(
	ctx context.Context,
	connectionId server.Id,
) *model.ProviderEgressLocation {
	return server.HandleError1(
		func() *model.ProviderEgressLocation {
			return model.GetFreshProviderEgressLocationForConnection(
				ctx,
				connectionId,
				model.ProviderEgressLocationMaxAge,
			)
		},
		func(err error) *model.ProviderEgressLocation {
			glog.Infof(
				"[ncc][%s]probed egress location lookup failed, using mmdb. err = %s\n",
				connectionId,
				err,
			)
			return nil
		},
	)
}

// Stores where a connection is. The precedence is connect/GEOMAP.md §6: the
// client's derived location, while it has one -- the sweep removes a row a
// day after the derivation that wrote it, so a row that is present is fresh
// -- and while it stays in the country a fresh probe observed, or with no
// probe in the lookup's country (derivedLocationRefusal); then a fresh egress
// probe (subject to probedLocationPreferred), then the mmdb lookup on the
// control ip, which is the genesis every derivation starts from.
func SetConnectionLocation(
	ctx context.Context,
	connectionId server.Id,
	clientIp string,
) (returnErr error) {
	// the mmdb lookup on the control ip. This is resolved up front even when
	// the probed path is about to win, because the probed path has to know how
	// precise the mmdb answer is before it can decide whether replacing it is
	// an improvement (see probedLocationPreferred), and because it costs no db
	// round trip -- it is an in-process maxminddb read plus an ARIN lookup.
	// `err` is deliberately not returned yet: a failed mmdb lookup is not a
	// reason to discard a perfectly good probed location.
	location, connectionLocationScores, err := GetLocationForIp(ctx, clientIp)

	// a provider probed through its own egress is located from that probe, not
	// from a lookup on its control-connection ip: the egress is where user
	// traffic actually exits, and an operator-run prober learns it by routing
	// geolocation lookups through the provider itself and cross-checking them
	// across several sources, then submits the result here. When a fresh
	// probed entry exists we prefer it over the built-in mmdb lookup on the
	// control ip -- subject to probedLocationPreferred, which is what stops the
	// probe making a provider *less* locatable than it was.
	// GetFreshProviderEgressLocationForConnection is
	// a single query joining network_client_connection to
	// provider_egress_location: this runs for every provider's connection on
	// the connect-announce path and inside a retry loop, so it must not cost
	// the two round trips (client lookup, then egress lookup) the naive
	// version would.
	//
	// The lookup is non-fatal by construction. model.Db raises non-transient,
	// non-connection postgres errors as a panic (see isTransientError /
	// isConnectionError in db.go). ConnectNetworkClientWithIpFamily contains a
	// raise from this function as a failed attempt; it used to escape before
	// connect registered its disconnect cleanup (connect/transport_announce.go),
	// tearing the connection down and leaving its network_client_connection
	// row orphaned as connected = true. Contained, it still costs the
	// connection its location until a retry, where mmdb would have placed it.
	//
	// The concrete hazard is deploy ordering. provider_egress_location is a
	// new table in this change; roll the binary before running
	// `bringyourctl db migrate` and every announce hits undefined_table
	// (42P01), which is neither transient nor a connection error, and every
	// connection in that window would lose its location. That failure mode
	// once cost this project ~30k orphaned rows, and deploy ordering is not
	// something a test suite catches.
	//
	// So: swallow ANY failure here and fall through to the mmdb path.
	// Deliberately not narrowed to transient errors -- the whole point is that
	// an unmigrated or otherwise unhappy database must not be able to break
	// connections. The probed location is an optimisation over mmdb, never a
	// requirement, so mmdb is the correct answer whenever it is unavailable.
	egress := freshProviderEgressLocationForConnection(ctx, connectionId)

	// A fresh probe decides the location only. It used to carry hosting and
	// proxy verdicts onto the connection's net-type scores as well, and those
	// came from ip-intelligence vendors the prober no longer consults
	// (connect/GEOMAP.md §11.3, D24); nothing reads them since the egress
	// index replaced the net-type score (§10), so a probed connection stores
	// NetTypeHosting and NetTypePrivacy as 0, exactly like an unprobed one.

	// A derived location (connect/GEOMAP.md §6) is the client's own co-signed
	// pings placing it, against the genesis they refined, so it comes first --
	// before the probe too, whose location the derivation already started from
	// when it was fresh. It is taken only with the lookup's genesis to store
	// beside it: without one, the next derivation would read the derived
	// location back as this connection's genesis and anchor to its own answer.
	// The lookup is non-fatal for the same deploy-ordering reason as the probe
	// lookup above.
	if err == nil {
		// model.GetDerivedLocationForConnection made non-fatal, for the reason
		// the egress lookup is: on any failure it logs and returns nil, which
		// reads as "no derived location", and the connection is located
		// exactly as it was before derived locations existed
		derivedLocation := func() *model.DerivedLocation {
			return server.HandleError1(
				func() *model.DerivedLocation {
					return model.GetDerivedLocationForConnection(ctx, connectionId)
				},
				func(err error) *model.DerivedLocation {
					glog.Infof(
						"[ncc][%s]derived location lookup failed, using the probe or mmdb. err = %s\n",
						connectionId,
						err,
					)
					return nil
				},
			)
		}
		// Stores the connection at its client's derived location, with the
		// mmdb lookup it was derived from as its genesis, and reports whether
		// it did. On false nothing was stored, and the connection is located
		// by the probe or the lookup as if there were no derived location. The
		// scores are the lookup's: net_type_foreign is the lookup's for the
		// parity the probed path keeps (arinForeignScore).
		setDerivedLocation := func(derived *model.DerivedLocation) bool {
			// the genesis row, created exactly as the mmdb path creates it.
			// CreateLocation raises on a place it cannot name; contained here,
			// so the derived path can only fall through to the paths that ran
			// before it existed, and never fail a connection they would have
			// located
			if r := server.HandleError(func() {
				model.CreateLocation(ctx, location)
			}); r != nil {
				glog.Infof("[ncc][%s]no genesis location row for the derived location, using the probe or mmdb. err = %s\n", connectionId, r)
				return false
			}
			scores := *connectionLocationScores
			genesisLocationId := location.LocationId
			scores.GenesisLocationId = &genesisLocationId
			if err := model.SetConnectionLocation(ctx, connectionId, derived.LocationId, &scores); err != nil {
				glog.Infof("[ncc][%s]could not set derived location. err = %s\n", connectionId, err)
				return false
			}
			return true
		}
		if derived := derivedLocation(); derived != nil {
			if refusal := derivedLocationRefusal(derived, location, egress); refusal != "" {
				// the probe or the lookup locates the connection, as if
				// there were no derived location
				connectionDerivedLocationRefusals.WithLabelValues(refusal).Inc()
				egressCountryCode := ""
				if egress != nil {
					egressCountryCode = egress.CountryCode
				}
				glog.Infof(
					"[ncc][%s]derived location in %q refused (%s): the lookup places the connection in %q, a fresh probe in %q; using the probe or mmdb\n",
					connectionId,
					derived.CountryCode,
					refusal,
					location.CountryCode,
					egressCountryCode,
				)
			} else if setDerivedLocation(derived) {
				return nil
			}
		}
	}

	if egress != nil && probedLocationPreferred(egress, location) {
		// no AccuracyKm: the probed location is not GeoLite2's, so its radius
		// does not describe it. The row stores NULL, and the derive phase
		// gives a probed genesis its own radius (connect/GEOMAP.md §5.1)
		scores := &model.ConnectionLocationScores{}
		addr, parseErr := netip.ParseAddr(clientIp)
		if parseErr != nil {
			return parseErr
		}
		// both databases classify the connection address on this path too,
		// so a probed provider carries the same two slots as an unprobed one
		arinInfo, oldArinInfo, arinErr := server.GetArinInfoPair(addr)
		if arinErr != nil {
			return arinErr
		}
		setArinConnectionFacts(scores, arinInfo, oldArinInfo)

		// keep the ARIN org-vs-country foreign check on the probed path too,
		// so a probed provider is ranked on equal terms with an equivalent
		// unprobed one (net_type_foreign feeds the ranking columns). It is
		// computed exactly as the mmdb path computes it in GetLocationForIp:
		// the ARIN org country of the control ip against the mmdb country of
		// that SAME control ip -- not the probed country, which is a different
		// question (whether probing changed the answer) and must not be
		// silently folded into this ranking penalty. It is recomputed here
		// rather than lifted off connectionLocationScores because that struct
		// is nil whenever GetLocationForIp failed, including the case where
		// mmdb resolved the ip fine but GuessLocationType could not classify
		// the result -- the foreign check is still meaningful there. Any
		// lookup failure just leaves NetTypeForeign at 0; it must never fail
		// or panic this path.
		if addr, err := netip.ParseAddr(clientIp); err == nil {
			if ipInfo, err := server.GetIpInfo(addr); err == nil {
				scores.NetTypeForeign = arinForeignScore(addr, ipInfo.CountryCode)
			}
		}
		setErr := model.SetConnectionLocation(ctx, connectionId, egress.LocationId, scores)
		if setErr == nil {
			connectionLocationScores = scores
			return nil
		}
		if errors.Is(setErr, model.ErrConnectionAddressNotRecorded) {
			// the client stopped providing: no path may locate it
			return setErr
		}
		// fall through to the mmdb path on a storage error
		glog.Infof("[ncc][%s]could not set probed egress location. err = %s\n", connectionId, setErr)
	}

	if err != nil {
		// server.Logger().Printf("Get ip for location error: %s", err)
		glog.Infof("[ncc][%s]could not find client location. err = %s\n", connectionId, err)
		return err
	}

	model.CreateLocation(ctx, location)
	// the stored location is the lookup's own, and so is its genesis
	genesisLocationId := location.LocationId
	connectionLocationScores.GenesisLocationId = &genesisLocationId
	err = model.SetConnectionLocation(ctx, connectionId, location.LocationId, connectionLocationScores)
	if err != nil {
		// server.Logger().Printf("Get ip for location error: %s", err)
		glog.Infof("[ncc][%s]could set connection location. err = %s\n", connectionId, err)
		return err
	}
	return nil
}

// The reasons derivedLocationRefusal refuses a derived location for.
const (
	// no fresh probe, and the derived place is in another country than the
	// lookup of the connection's address
	derivedLocationRefusalUnprobedCrossing = "unprobed_crossing"
	// a fresh probe observed the exit in another country than the derived
	// place
	derivedLocationRefusalProbeDisagrees = "probe_disagrees"
	// the derived row names no country the location table knows
	derivedLocationRefusalNoCountry = "no_country"
)

var connectionDerivedLocationRefusals = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_connection_derived_location_refusals",
	Help: "Provider connections located without their derived (ping-solved) location, by reason: unprobed_crossing for a derived place in another country than the lookup of the connection's address with no fresh probe to agree, probe_disagrees for one in another country than a fresh probe observed the exit in, no_country for a derived row that names no country",
}, []string{"reason"})

func init() {
	prometheus.MustRegister(connectionDerivedLocationRefusals)
}

// Why a connection may not be listed at its client's derived location, or ""
// when it may (owner decision 2026-12-18, (d)). The derivation solves where
// the device sits from its pings (connect/GEOMAP.md §5); a fit that crosses a
// country border is listed only when a fresh egress probe agrees, since the
// probe is where the traffic exits and a country is what a caller asks for.
// With a fresh probe the derived place must be in the probe's country,
// whatever the lookup says. Without one it must be in the lookup's country,
// the place the connection's address states: an unprobed fit that crosses it
// once listed whole fleets across a border on residuals of thousands of
// kilometres (GEOMAP §5.4 sets no residual bound). A refused connection is
// located by the probe or the lookup, as one without a derived location is.
// stated is the lookup's location, never nil; egress is the fresh probe, or
// nil.
func derivedLocationRefusal(
	derived *model.DerivedLocation,
	stated *model.Location,
	egress *model.ProviderEgressLocation,
) string {
	derivedCountryCode := strings.TrimSpace(derived.CountryCode)
	if derivedCountryCode == "" {
		return derivedLocationRefusalNoCountry
	}
	if egress != nil {
		if !strings.EqualFold(egress.CountryCode, derivedCountryCode) {
			return derivedLocationRefusalProbeDisagrees
		}
		return ""
	}
	if !strings.EqualFold(stated.CountryCode, derivedCountryCode) {
		return derivedLocationRefusalUnprobedCrossing
	}
	return ""
}

// probedLocationPreferred decides whether the probed egress location should be
// written for this connection instead of the mmdb location resolved from the
// control ip. mmdbLocation is nil when the mmdb lookup failed.
//
// Read this before changing it: the naive rule -- "a probe is better evidence
// than mmdb, so the probe always wins" -- is wrong, and produced a live
// regression. The probed location is not always as *precise* as the mmdb one.
// SubmitProviderEgressLocation stores a city only when GeoLite2 places the exit
// within ProviderEgressRules.CityConfidentRadiusKm; anything coarser is stored
// at its region or country, deliberately, so a probe never pins a provider to
// a city GeoLite2 itself is unsure of. A region- or country-granular probe is
// the common case for a wide-radius exit, not a rare one.
//
// Letting that country row overwrite an mmdb *city* row would drop the provider
// out of every city filter in FindProviders2 and GetProviderLocations. Being
// probed would make a provider less discoverable than never having been probed
// at all -- a penalty for participating.
//
// So the rule is: a probe may CORRECT the location, but never COARSEN it.
//
//   - The probe stored a city (CityConfident): it is at least as precise as
//     anything mmdb has, and it is better evidence. It wins.
//   - No usable mmdb answer: the probe is the only evidence there is. It wins.
//   - The mmdb answer is itself country-granular: nothing to lose. The probe
//     wins, and this is the case country-level correction exists for.
//   - The mmdb answer is city- or region-granular in a DIFFERENT country: the
//     mmdb row is not more precise, it is precisely wrong, and its city is a
//     city in the wrong country. The probe wins. This is the other half of
//     country-level correction and the reason this is not just "keep whichever
//     is finer".
//   - The mmdb answer is city- or region-granular in the SAME country the probe
//     reports: the probe agrees with mmdb and adds nothing except a loss of
//     granularity. mmdb wins.
//
// CityConfident is used as the probed row's granularity because the schema
// invariant is that provider_egress_location.location_id is a city row exactly
// when city_confident is set (see the provider_egress_location migration and
// SubmitProviderEgressLocation). Reading it off the flag keeps this on the hot
// connect-announce path without a second query for the location row's type.
func probedLocationPreferred(
	egress *model.ProviderEgressLocation,
	mmdbLocation *model.Location,
) bool {
	if egress.CityConfident {
		return true
	}
	if mmdbLocation == nil {
		return true
	}
	if mmdbLocation.LocationType != model.LocationTypeCity &&
		mmdbLocation.LocationType != model.LocationTypeRegion {
		return true
	}
	// both country codes are stored lowercased -- SubmitProviderEgressLocation
	// lowercases the probed one and GetLocationForIp takes mmdb's, which the
	// location table also stores lowercased -- but fold anyway rather than let
	// a casing difference read as a country disagreement and silently coarsen.
	return !strings.EqualFold(egress.CountryCode, mmdbLocation.CountryCode)
}

/*
func SetMissingConnectionLocations(ctx context.Context, minTime time.Time) {
	connectionIpStrs := map[server.Id]string{}

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
				    network_client_connection.connection_id,
				    network_client_connection.client_address
				FROM network_client_connection

				LEFT JOIN network_client_location ON network_client_location.connection_id = network_client_connection.connection_id

				WHERE
					network_client_connection.connect_time < $1 AND
					network_client_connection.connected AND
					network_client_location.connection_id IS NULL
			`,
			minTime,
		)

		server.WithPgResult(result, err, func() {
			for result.Next() {
				var connectionId server.Id
				var clientAddress string
				server.Raise(result.Scan(
					&connectionId,
					&clientAddress,
				))
				host, _, err := server.ParseClientAddress(clientAddress)
				if err == nil {
					connectionIpStrs[connectionId] = host
				} else {
					glog.Infof("[ncc][%s]Could not parse client address. Skipping.\n", connectionId)
				}
			}
		})
	})

	for connectionId, ipStr := range connectionIpStrs {
		SetConnectionLocation(ctx, connectionId, ipStr)
	}
}
*/
