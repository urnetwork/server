// Package localclient dispatches hosted client control through the platform's
// authenticated model/controller boundaries without a public API round trip.
package localclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// One hosted parent owns its derived clients. Its contract origin
// notifications are its owner's shared instance when the owner passes one
// (AuthoritySettings), which the authority borrows and never closes, and
// otherwise its own, which it closes with itself. Credential state is locked
// only for a scalar copy; database/controller calls run outside that lock.
// Close follows the hosted device's completed join.
type Authority struct {
	networkId server.Id
	userId    server.Id
	clientId  server.Id
	deviceId  server.Id
	// the parent credential's pro claim: whether its network had Pro when the
	// credential was minted
	pro           bool
	apiUrl        string
	stateLock     sync.Mutex
	parentJwt     string
	notifications *model.ContractOriginNotifications
	// whether notifications were built for this authority alone, so Close
	// closes them; a borrowed owner's instance outlives every authority
	ownsNotifications bool
	// cancels the context of owned notifications; a no-op for borrowed ones
	cancel    context.CancelFunc
	closeOnce sync.Once
	closed    atomic.Bool
	// the hosting process's appearance counter, nil when it has none; the
	// process owns and closes it
	appearances *model.ProviderAppearances
	// the owner's concurrent registration bound; nil admits everything
	mintAdmission *MintAdmission
	// Whether the device can route a new flow (SetRoutable); unset reads as
	// routable, which takes no reserved registration.
	routable atomic.Pointer[func() bool]
	// the reserved registrations left to this device (MintAdmission)
	reservedMints atomic.Int64
	// the owner's concurrent contract creation bound; nil admits everything
	contractAdmission *ContractAdmission
	// The exit class every discovery through this authority requires
	// (SetExitClass); unset or empty requires none.
	exitClass atomic.Pointer[string]
	// whether every discovery through this authority answers the requested
	// location only (SetStrictLocation)
	strictLocation atomic.Bool

	// Nil in production. Tests hold an admitted contract creation here, with
	// its slot taken, before its credential is read.
	afterContractAdmissionForTest func()
}

// SetExitClass makes every find-providers2 request through this authority
// require exitClass (model.FindProviders2Args.ExitClass), whatever the
// request carries: a residential-locked hosted proxy's device sets it at
// construction (model.ProxyDeviceConfig.ExitClass), before it discovers, so
// none of its windows, named redials or modern confirmations can reach an
// exit outside the class. Empty requires none.
func (self *Authority) SetExitClass(exitClass string) {
	self.exitClass.Store(&exitClass)
}

// The request with this authority's exit class, which a request cannot
// remove or change.
func (self *Authority) withExitClass(args *model.FindProviders2Args) {
	if exitClass := self.exitClass.Load(); exitClass != nil && *exitClass != "" {
		args.ExitClass = *exitClass
	}
}

// SetStrictLocation makes every find-providers2 request through this authority
// strict (model.FindProviders2Args.Strict), whatever the request carries: a
// hosted proxy created to stay in its location sets it at construction
// (model.ProxyDeviceState.StrictLocation), before it discovers. False leaves
// each request as its device sends it.
func (self *Authority) SetStrictLocation(strict bool) {
	self.strictLocation.Store(strict)
}

// The request made strict where this authority is, which a request cannot
// undo.
func (self *Authority) withStrictLocation(args *model.FindProviders2Args) {
	if self.strictLocation.Load() {
		args.Strict = true
	}
}

// Owner-supplied bounds and shared services. The owner constructs them once
// and shares them with every authority it creates, and closes the contract
// creation bound and the notifications once those authorities have stopped;
// nil keeps the unbounded legacy behavior.
type AuthoritySettings struct {
	MintAdmission     *MintAdmission
	ContractAdmission *ContractAdmission
	// The owner's contract origin notifications, shared by all of its
	// authorities instead of one instance (16 bucket and 2 publisher
	// goroutines and a publish queue) per authority. Watches and route
	// refusals are keyed by the (source, destination) pair, never by
	// authority: a watch is registered and closed by its own request, and a
	// refusal recorded through one authority is the right answer for an
	// identical request through another. Nil builds one per authority, which
	// the authority closes with itself.
	ContractOriginNotifications *model.ContractOriginNotifications
}

// Signature, audience, current client and credential rotation are checked now
// and again on every operation. A local address is never an authentication.
func New(ctx context.Context, token, apiUrl string) (*Authority, error) {
	return NewWithSettings(ctx, token, apiUrl, nil)
}

// New with the owner's shared bounds.
func NewWithSettings(ctx context.Context, token, apiUrl string, settings *AuthoritySettings) (*Authority, error) {
	if settings == nil {
		settings = &AuthoritySettings{}
	}
	ctx = session.WithStateQuerySource(ctx, session.StateQueryHostedBootstrap)
	return server.HandleError2(func() (*Authority, error) {
		claims, err := session.ParseByJwtForAudience(ctx, token, session.ByJwtAudienceApi)
		if err != nil {
			return nil, err
		}
		if err = session.ValidateByJwtState(ctx, claims, true); err != nil {
			return nil, err
		}
		base, err := url.Parse(strings.TrimRight(apiUrl, "/"))
		if err != nil || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || base.Scheme != "http" && base.Scheme != "https" {
			return nil, errors.New("local API origin is invalid")
		}
		return newAuthority(ctx, claims, token, apiUrl, settings), nil
	}, func(err error) (*Authority, error) { return nil, err })
}

// Builds a validated parent's authority: claims carries its client and device
// ids, and settings is non-nil. Without the owner's shared notifications in
// settings, the authority builds its own and owns them.
func newAuthority(ctx context.Context, claims *session.ByJwt, token string, apiUrl string, settings *AuthoritySettings) *Authority {
	notifications := settings.ContractOriginNotifications
	ownsNotifications := notifications == nil
	cancel := context.CancelFunc(func() {})
	if ownsNotifications {
		var publisherCtx context.Context
		publisherCtx, cancel = context.WithCancel(context.WithoutCancel(ctx))
		notifications = model.NewContractOriginNotifications(publisherCtx, model.DefaultContractOriginNotificationSettings())
	}
	authority := &Authority{
		networkId:         claims.NetworkId,
		userId:            claims.UserId,
		clientId:          *claims.ClientId,
		deviceId:          *claims.DeviceId,
		pro:               claims.Pro,
		apiUrl:            strings.TrimRight(apiUrl, "/"),
		parentJwt:         token,
		notifications:     notifications,
		ownsNotifications: ownsNotifications,
		cancel:            cancel,
		appearances:       model.GetProviderAppearances(ctx),
		mintAdmission:     settings.MintAdmission,
		contractAdmission: settings.ContractAdmission,
	}
	authority.reservedMints.Store(settings.MintAdmission.reservedCountPerDevice(claims.Pro))
	return authority
}

// Whether the parent credential's network had Pro when the credential was
// minted: its pro claim. A hosted device reads its plan from it once, at
// construction. A hosted session is reused for up to two hours
// (proxy hosted_session_reuse.go), so a plan change reaches the next device
// built on a newly minted session.
func (self *Authority) Pro() bool {
	return self.pro
}

// The parent credential's network, which pays for what the authority's device
// carries.
func (self *Authority) NetworkId() server.Id {
	return self.networkId
}

// Sets how the authority learns whether its device can route a new flow. While
// it cannot, the device's registrations may take the owner's reserved slots
// (MintAdmission). Set it before the device's windows start; the probe runs
// only when the shared slots are full, outside every admission lock.
func (self *Authority) SetRoutable(routable func() bool) {
	if routable == nil {
		self.routable.Store(nil)
		return
	}
	self.routable.Store(&routable)
}

// Whether the device reported that it cannot route a new flow.
func (self *Authority) noRoute() bool {
	routable := self.routable.Load()
	return routable != nil && !(*routable)()
}

// Must be called only after the hosted device has joined every control owner,
// so none of its requests still holds a watch. The owner's shared
// notifications stay open for its other authorities; only owned ones close.
func (self *Authority) Close() {
	self.closeOnce.Do(func() {
		self.closed.Store(true)
		self.cancel()
		if self.ownsNotifications {
			self.notifications.Close()
		}
	})
}

func (self *Authority) token() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.parentJwt
}

func (self *Authority) authenticate(ctx context.Context, token string, parentOnly bool) (*session.ClientSession, error) {
	claims, err := self.parseClaimsPreflight(ctx, token, parentOnly)
	if err != nil {
		return nil, err
	}
	if *claims.ClientId == self.clientId {
		err = session.ValidateByJwtState(ctx, claims, true)
	} else {
		err = session.ValidateByJwtStateForParent(ctx, claims, self.clientId)
	}
	if err != nil {
		if errors.Is(err, session.ErrAuthUnavailable) || errors.Is(err, session.ErrSessionStoreUnavailable) {
			return nil, &connect.HttpStatusError{StatusCode: http.StatusServiceUnavailable}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &connect.HttpStatusError{StatusCode: http.StatusUnauthorized}
	}
	return self.newSession(ctx, claims), nil
}

// Signature, audience and owning account/parent binding are local preflight.
// Child source ownership and live state are checked together by authenticate;
// parent-only mint instead validates live state in its writing transaction.
func (self *Authority) parseClaimsPreflight(ctx context.Context, token string, parentOnly bool) (*session.ByJwt, error) {
	if self.closed.Load() {
		return nil, context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	claims, err := session.ParseByJwtForAudience(ctx, token, session.ByJwtAudienceApi)
	if err != nil {
		if errors.Is(err, session.ErrAuthUnavailable) || errors.Is(err, session.ErrSessionStoreUnavailable) {
			return nil, &connect.HttpStatusError{StatusCode: http.StatusServiceUnavailable}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &connect.HttpStatusError{StatusCode: http.StatusUnauthorized}
	}
	if claims.NetworkId != self.networkId || claims.UserId != self.userId || claims.ClientId == nil || claims.DeviceId == nil {
		return nil, &connect.HttpStatusError{StatusCode: http.StatusUnauthorized}
	}
	if *claims.ClientId == self.clientId {
		if *claims.DeviceId != self.deviceId {
			return nil, &connect.HttpStatusError{StatusCode: http.StatusUnauthorized}
		}
	} else if parentOnly {
		return nil, &connect.HttpStatusError{StatusCode: http.StatusUnauthorized}
	}
	return claims, nil
}

// The operation owns the session and must validate its claims before writing.
func (self *Authority) newSession(ctx context.Context, claims *session.ByJwt) *session.ClientSession {
	ctx = model.WithContractOriginNotifications(ctx, self.notifications)
	if self.appearances != nil {
		ctx = model.WithProviderAppearances(ctx, self.appearances)
	}
	return session.NewLocalClientSession(ctx, "0.0.0.0:0", claims)
}

// Restored window identities belong to the durable parent, not merely an
// in-memory minted set. The primary-key read also fences another hosted client
// in the same network; it never locks a shared financial row.
func (self *Authority) ownsChild(ctx context.Context, id server.Id) bool {
	var owned bool
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM network_client WHERE client_id=$1 AND source_client_id=$2 AND network_id=$3 AND active=true)`, id, self.clientId, self.networkId).Scan(&owned))
	})
	return owned
}

// Typed conversion keeps the existing wire schema without maintaining a
// second partial copy of discovery, credential or error result fields.
func convert[T any](value any) (*T, error) {
	b, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var out T
	err = json.Unmarshal(b, &out)
	return &out, err
}

// A mint reaches the authority by two paths, the hosted device's api through
// the local api (Post) and its windows' credentials (connect
// NetworkClientCredentials), and both end here. The owner's registration bound
// admits it first; a keyed mint then runs under the route's record of its key
// (authority_idempotency.go), and any other as before keys.
func (self *Authority) AuthNetworkClient(ctx context.Context, args *connect.AuthNetworkClientArgs) (*connect.AuthNetworkClientResult, error) {
	ctx = session.WithStateQuerySource(ctx, session.StateQueryHostedMint)
	return server.HandleError2(func() (*connect.AuthNetworkClientResult, error) {
		if args == nil || args.ClientId != nil || args.SourceClientId == nil || server.Id(*args.SourceClientId) != self.clientId {
			return nil, errors.New("local mint requires its owning parent")
		}
		if self.closed.Load() {
			return nil, context.Canceled
		}
		// waits for a slot, and is refused, before any credential, record or
		// database read: past the bound a burst of keyed window mints costs
		// the record nothing
		lane, err := self.mintAdmission.acquire(ctx, self.noRoute, &self.reservedMints)
		if err != nil {
			return nil, err
		}
		defer self.mintAdmission.release(lane)
		if key, ok := connect.IdempotencyKeyFromContext(ctx); ok {
			return self.idempotentAuthNetworkClient(ctx, key, args)
		}
		return self.authNetworkClientAdmitted(ctx, args)
	}, func(err error) (*connect.AuthNetworkClientResult, error) { return nil, err })
}

// The mint itself, once the registration bound admitted it, without the record
// of a key.
func (self *Authority) authNetworkClientAdmitted(ctx context.Context, args *connect.AuthNetworkClientArgs) (*connect.AuthNetworkClientResult, error) {
	return server.HandleError2(func() (*connect.AuthNetworkClientResult, error) {
		claims, err := self.parseClaimsPreflight(ctx, self.token(), true)
		if err != nil {
			return nil, err
		}
		s := self.newSession(ctx, claims)
		defer s.Cancel()
		request, err := convert[model.AuthNetworkClientArgs](args)
		if err != nil {
			return nil, err
		}
		result, err := controller.AuthNetworkClientFromParent(request, s)
		if errors.Is(err, model.ErrClientParentInactive) {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, &connect.HttpStatusError{StatusCode: http.StatusUnauthorized}
		}
		if err != nil {
			return nil, err
		}
		return convert[connect.AuthNetworkClientResult](result)
	}, func(err error) (*connect.AuthNetworkClientResult, error) { return nil, err })
}

func (self *Authority) RemoveNetworkClient(ctx context.Context, args *connect.RemoveNetworkClientArgs) (*connect.RemoveNetworkClientResult, error) {
	ctx = session.WithStateQuerySource(ctx, session.StateQueryHostedRetire)
	// its own window client: the removal's notices go to connect alone
	ctx = model.WithClientRemovedOwnRetirement(ctx)
	return server.HandleError2(func() (*connect.RemoveNetworkClientResult, error) {
		if args == nil || server.Id(args.ClientId) == self.clientId || !self.ownsChild(ctx, server.Id(args.ClientId)) {
			return nil, errors.New("local retirement requires an owned derived client")
		}
		s, err := self.authenticate(ctx, self.token(), true)
		if err != nil {
			return nil, err
		}
		defer s.Cancel()
		result, err := model.RemoveNetworkClient(&model.RemoveNetworkClientArgs{ClientId: server.Id(args.ClientId)}, s)
		if err != nil {
			return nil, err
		}
		return convert[connect.RemoveNetworkClientResult](result)
	}, func(err error) (*connect.RemoveNetworkClientResult, error) { return nil, err })
}

func (self *Authority) ConnectControl(ctx context.Context, token string, args *connect.ConnectControlArgs) (*connect.ConnectControlResult, error) {
	ctx = session.WithStateQuerySource(ctx, session.StateQueryHostedControl)
	return server.HandleError2(func() (*connect.ConnectControlResult, error) {
		if args == nil {
			return nil, errors.New("local control request is absent")
		}
		// a closed authority or an ended request reports its lifecycle
		if self.closed.Load() {
			return nil, context.Canceled
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		// A pack of one audit is answered empty before contract admission
		// and any credential, Redis or database read
		// (controller/connect_control_discard.go). Any other pack, more than
		// one audit included, authenticates below.
		if controller.DiscardConnectControlPack(args.Pack, token != "") {
			return &connect.ConnectControlResult{}, nil
		}
		if self.contractAdmission != nil && createsContractsOnly(args.Pack) {
			// a closed authority or an ended request reports its lifecycle,
			// not a rate limit
			if self.closed.Load() {
				return nil, context.Canceled
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			default:
			}
			// refused before any credential or database read; the slot is
			// held until the controller has returned
			if !self.contractAdmission.tryAcquire() {
				return nil, contractAdmissionRefusedError()
			}
			defer self.contractAdmission.release()
			if self.afterContractAdmissionForTest != nil {
				self.afterContractAdmissionForTest()
			}
		}
		s, err := self.authenticate(ctx, token, false)
		if err != nil {
			return nil, err
		}
		defer s.Cancel()
		result, err := controller.ConnectControl(&controller.ConnectControlArgs{Pack: args.Pack}, s)
		if err != nil {
			return nil, err
		}
		return convert[connect.ConnectControlResult](result)
	}, func(err error) (*connect.ConnectControlResult, error) {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, err
	})
}

func (self *Authority) FindProviders2(ctx context.Context, token string, args *connect.FindProviders2Args) (*connect.FindProviders2Result, error) {
	ctx = session.WithStateQuerySource(ctx, session.StateQueryHostedDiscovery)
	return server.HandleError2(func() (*connect.FindProviders2Result, error) {
		if args == nil {
			return nil, errors.New("local discovery request is absent")
		}
		s, err := self.authenticate(ctx, token, true)
		if err != nil {
			return nil, err
		}
		defer s.Cancel()
		request, err := convert[model.FindProviders2Args](args)
		if err != nil {
			return nil, err
		}
		self.withExitClass(request)
		self.withStrictLocation(request)
		// the Quality pool follows the plan of the network that owns the
		// hosted proxy (owner, 2026-12-09: "Yes, Pro proxies use Quality"),
		// and only modern providers are answered, whatever the device's
		// profile asks (model.FindProviders2ForLookup)
		result, err := model.FindProviders2(model.FindProviders2ForLookup(request, s, model.FindProviders2LookupHosted), s)
		if err != nil {
			return nil, err
		}
		return convert[connect.FindProviders2Result](result)
	}, func(err error) (*connect.FindProviders2Result, error) { return nil, err })
}

func (self *Authority) requestPath(requestUrl string) (string, error) {
	path, _, err := self.requestPathQuery(requestUrl)
	return path, err
}

// The path and, for a key history read only, whether it asks for registration
// v2 (connect ClientKeyHistoryRegistrationV2Query, "registration=v2"). A
// devices list read may carry its page or one-device query
// (networkClientsListQuery). Any other query is refused, as before.
func (self *Authority) requestPathQuery(requestUrl string) (path string, registrationV2 bool, resultErr error) {
	if !strings.HasPrefix(requestUrl, self.apiUrl+"/") {
		return "", false, errors.New("local API request escaped its origin")
	}
	u, err := url.Parse(requestUrl)
	if err != nil || u.Fragment != "" {
		return "", false, errors.New("local API request URL is invalid")
	}
	path = strings.TrimPrefix(requestUrl, self.apiUrl)
	if u.RawQuery == "" {
		return path, false, nil
	}
	path = strings.TrimSuffix(path, "?"+u.RawQuery)
	if path == "/network/clients" {
		if _, ok := networkClientsListQuery(u.RawQuery); ok {
			return path, false, nil
		}
		return "", false, errors.New("local API request URL is invalid")
	}
	query := controller.ClientKeyHistoryRegistrationParameter + "=" + controller.ClientKeyHistoryRegistrationV2
	if !strings.HasPrefix(path, "/key/") || !strings.HasSuffix(path, "/history") || u.RawQuery != query {
		return "", false, errors.New("local API request URL is invalid")
	}
	return path, true, nil
}

// Reads a devices list read's query (`?` and after): its `client_id`,
// `limit` and `cursor`, each at most once, and no other parameter. Nil when
// the read has none of them, or only empty ones: the whole list.
func networkClientsListQuery(rawQuery string) (*model.ListNetworkClientsArgs, bool) {
	query, err := url.ParseQuery(strings.TrimPrefix(rawQuery, "?"))
	if err != nil {
		return nil, false
	}
	for key, values := range query {
		switch key {
		case "client_id", "cursor", "limit":
		default:
			return nil, false
		}
		if len(values) != 1 {
			return nil, false
		}
	}
	listNetworkClients := &model.ListNetworkClientsArgs{
		ClientId: query.Get("client_id"),
		Cursor:   query.Get("cursor"),
		Limit:    query.Get("limit"),
	}
	if listNetworkClients.ClientId == "" && listNetworkClients.Cursor == "" && listNetworkClients.Limit == "" {
		return nil, true
	}
	return listNetworkClients, true
}

// Only owned control operations are dispatched. Unsupported calls fail closed
// locally, never retry through HTTP under another authority.
func (self *Authority) Get(ctx context.Context, requestUrl, token string) ([]byte, error) {
	return server.HandleError2(func() ([]byte, error) {
		path, registrationV2, err := self.requestPathQuery(requestUrl)
		if err != nil {
			return nil, err
		}
		ctx = session.WithStateQuerySource(ctx, authorityStateQuerySource("GET", path))
		if token == "" && strings.HasPrefix(path, "/key/") {
			token = self.token()
		}
		s, err := self.authenticate(ctx, token, true)
		if err != nil {
			return nil, err
		}
		defer s.Cancel()
		var result any
		switch path {
		case "/auth/refresh":
			var refreshed *controller.RefreshTokenResult
			refreshed, err = controller.RefreshToken(s)
			if session.RenewalRefused(err) {
				// rotated, removed or revoked after authenticate's check: the
				// 401 authenticate gives the same token
				return nil, &connect.HttpStatusError{StatusCode: http.StatusUnauthorized}
			}
			result = refreshed
			if err == nil && refreshed != nil && refreshed.Error == nil && refreshed.ByJwt != "" {
				self.stateLock.Lock()
				if self.parentJwt == token {
					self.parentJwt = refreshed.ByJwt
				}
				self.stateLock.Unlock()
			}
		case "/subscription/balance":
			result, err = controller.SubscriptionBalanceForStorefront("", s)
		case "/network/provider-locations":
			result, err = model.GetProviderLocations(s)
		case "/network/clients":
			// the sdk reads the devices a page or one device at a time, as
			// GET /network/clients serves them (handlers.NetworkClients)
			listNetworkClients, _ := networkClientsListQuery(strings.TrimPrefix(requestUrl, self.apiUrl+path))
			if listNetworkClients == nil {
				result, err = model.GetNetworkClients(s)
			} else {
				result, err = model.ListNetworkClients(listNetworkClients, s)
			}
		case "/network/peers":
			result, err = model.GetNetworkPeersForSession(s)
		default:
			parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
			if len(parts) < 2 || parts[0] != "key" {
				return nil, errors.New("unsupported local API operation")
			}
			id, parseErr := server.ParseId(parts[1])
			if parseErr != nil {
				return nil, parseErr
			}
			if len(parts) == 2 {
				result, err = controller.GetClientKey(&controller.GetClientKeyArgs{ClientId: id}, s)
			} else if len(parts) == 3 && parts[2] == "history" {
				result, err = controller.GetClientKeyHistory(&controller.GetClientKeyHistoryArgs{ClientId: id, RegistrationV2: registrationV2}, s)
			} else {
				return nil, errors.New("unsupported local key operation")
			}
		}
		if err != nil {
			return nil, err
		}
		return json.Marshal(result)
	}, func(err error) ([]byte, error) { return nil, err })
}

func (self *Authority) Post(ctx context.Context, requestUrl string, body []byte, token string) ([]byte, error) {
	return server.HandleError2(func() ([]byte, error) {
		path, err := self.requestPath(requestUrl)
		if err != nil {
			return nil, err
		}
		ctx = session.WithStateQuerySource(ctx, authorityStateQuerySource("POST", path))
		if len(body) > 1024*1024 {
			return nil, errors.New("local control request exceeds bound")
		}
		if path == "/connect/control" {
			var args connect.ConnectControlArgs
			if err = json.Unmarshal(body, &args); err != nil {
				return nil, err
			}
			r, e := self.ConnectControl(ctx, token, &args)
			if e != nil {
				return nil, e
			}
			return json.Marshal(r)
		}
		s, err := self.authenticate(ctx, token, true)
		if err != nil {
			return nil, err
		}
		defer s.Cancel()
		var result any
		switch path {
		case "/network/find-providers2":
			var args model.FindProviders2Args
			if err = json.Unmarshal(body, &args); err == nil {
				self.withExitClass(&args)
				self.withStrictLocation(&args)
				result, err = model.FindProviders2(model.FindProviders2ForLookup(&args, s, model.FindProviders2LookupHosted), s)
			}
		case "/network/find-provider-locations":
			var args model.FindLocationsArgs
			if err = json.Unmarshal(body, &args); err == nil {
				result, err = model.FindProviderLocations(&args, s)
			}
		case "/network/find-locations":
			var args model.FindLocationsArgs
			if err = json.Unmarshal(body, &args); err == nil {
				result, err = model.FindLocations(&args, s)
			}
		case "/network/auth-client":
			var args connect.AuthNetworkClientArgs
			if err = json.Unmarshal(body, &args); err == nil {
				result, err = self.AuthNetworkClient(ctx, &args)
			}
		case "/network/remove-client":
			var args connect.RemoveNetworkClientArgs
			if err = json.Unmarshal(body, &args); err == nil {
				result, err = self.RemoveNetworkClient(ctx, &args)
			}
		default:
			return nil, errors.New("unsupported local API operation")
		}
		if err != nil {
			return nil, err
		}
		return json.Marshal(result)
	}, func(err error) ([]byte, error) { return nil, err })
}
