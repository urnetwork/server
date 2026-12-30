package sidecart3

// T3's enrolled sidecars (§22.7's S1, F1; TEST-M2-11; I-6, I-7): a sidecar.Sidecar, NewSidecar's own, that enrolls
// through server's own api and connects on server's exchange, so a scenario whose clause a fake api proves nothing
// about runs on what production gives a device.
//
//   - T3Api is server's api in process: every request a sidecar or a scenario sends goes through server's router over
//     api's and oauth's route tables, as api's listener serves it, from a documentation address. Every credential an
//     answer carries (by_client_jwt, by_jwt, auth_key, close) and every bearer a request presents is handed to the Net's
//     capture as a secret, so the scan looks for each in every form, everywhere it reads.
//   - T3Api is the service origins' lb too: a request whose host is a service's origin (ServiceOrigin), for a service a
//     test serves through ServeService, goes to that service's handler, as warp routes the service's host to its
//     block, served in process from the same documentation address with its bearer handed to the capture; its answer
//     streams, so a long-lived one reaches its client as the handler writes it. A service nobody serves answers as api
//     does, as before: server's router, which knows none of its routes. The services a test may serve are
//     T3SidecarSettings.ServiceNames: the four a sidecar's settings name (evs, gkm, sockets, dns) and those whose
//     api-facing routes a test reaches beside them (tlsedge, smtpedge, mxedge, mcp).
//   - A T3Sidecar is a sidecar on a memory instance whose SidecarApi reaches T3Api (sidecar.SidecarApiPlatform) and
//     whose client generations run on server's exchange (exchange.go): its own client id and token, an h1 transport to
//     server's ConnectHandler, which checks the token, and server's controller for its control. Everything it logs, up to
//     verbosity 1, goes to the capture (CC4). Its host reports no credential store of this machine's, as a T2 sidecar's
//     does (D-TRUST-3). Its service clients send on SidecarApi's transport, so each reaches the service a test serves at
//     its origin.
//
// A T3 sidecar uses real time by default. Server's api and exchange still judge DPoP proofs and refreshes on real
// time if a scenario supplies a device clock.
//
// A T3 Net's own AddSidecar runs its sidecars here too, through the Net's sidecar tier (sidecar_tier.go), which fills a
// sidecartest sidecar's settings as StartT3Sidecar does and keeps the Net's clock. Not here: a sidecar's control over
// api's /connect/control route, which server's controller answers in process here, as exchange.go's clients' does.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/filedoc"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api"
	"github.com/urnetwork/server/router"
)

// What T3's sidecars run with.
type T3SidecarSettings struct {
	// The origin a T3 sidecar names for api. T3Api serves its requests in process.
	ApiOrigin string
	// The OAuth issuer and token origin. Empty uses ApiOrigin, as in earlier T3 scenarios.
	AuthOrigin string
	// The origin it names for each service, the service's name in place of %s: .example hosts nothing dials, since
	// T3Api serves each in process, through the handler a test serves it with (T3Api.ServeService).
	ServiceOriginFormat string
	// The services a test may serve at their origins: evs, gkm, sockets and dns, which a sidecar's settings name, and
	// tlsedge, smtpedge, mxedge and mcp, whose api-facing routes a test reaches through T3Api. A name outside it is
	// refused, so a misspelt service never answers as api.
	ServiceNames []string
	// The documentation address each request comes from (RFC 5737), which server hashes for its rate limits.
	RemoteAddr string
	// The verbosity a sidecar's log reaches the capture up to: connect's per-frame tracing stays out of memory.
	MaxLogLevel int32
	// How long, in real time, waiting on a sidecar's state may take before it fails: a broken run's bound, since
	// connect's timers and server's are real.
	StateTimeout time.Duration
	// How long, in real time, closing a sidecar may take.
	CloseTimeout time.Duration
	// Optional device clock for a scenario that controls timers. Keep it close to real time for server authentication.
	// A device whose own SidecarSettings name a clock keeps that one.
	DeviceClock sidecar.Clock
	// Whether api dates its answers, as every http server does: real time, which it judges a DPoP proof's iat on. A
	// device whose clock moved reads api's time from it and signs a refused proof once more (§7.4, QD-757). False sends
	// no Date, for a world whose log runs on the device clock: its devices date statements by api's time once they know it.
	DateAnswers bool
	// Optional clock of each device's client of evs. A case that moves DeviceClock by days gives it real time: evs keeps
	// that time, and takes no push dated ahead of it. nil leaves the client the device's own clock.
	EvsClock sidecar.Clock
	// Optional store medium for each device. A nil result keeps the memory backend.
	StoreBackendForDevice func(name string) (sidecar.SidecarStoreBackend, error)
	// How each sidecar's requests to the compute service travel, given the api that serves the service's origin. nil, or a
	// nil answer, leaves the sidecar its own client, which dials the origin.
	ComputeTransport func(api *T3Api) http.RoundTripper
	// The keys of an answer's JSON whose string values are credentials.
	SecretAnswerKeys []string
	// Told each line a sidecar logs up to MaxLogLevel, with the sidecar's name, beside the capture: what a world keeps
	// for a stalled phase's dump. nil tells nothing. Called on the logging goroutine, so it must not block.
	LogTee func(name string, line string)
	// Told each error a sidecar logs, as LogTee is told every line. nil tells nothing.
	ErrorTee func(name string, line string)
	// Told every event of every run of a sidecar, a restart's included, on the sidecar's own dispatch, so it must not
	// block: what a world listens to for alarms. nil tells nothing.
	EventTee func(name string, event sidecar.SidecarEvent)
	// Told the client of each config follower of a sidecar as it stands, a restart's included, before the device goes on:
	// what a case hears its network's log by from the first, since a client lets go of its older entries. nil tells
	// nothing.
	ConfigTee func(name string, client *sidecar.ConfigClient)
	// Told each request api served and its answer, head and body, as the caller sent it: what a case scans for its
	// canaries. nil tells nothing. Called on the caller's goroutine once api has answered.
	ApiTee func(request *http.Request, body []byte, status int, answer []byte)
}

func (self *T3SidecarSettings) authOrigin() string {
	if self.AuthOrigin != "" {
		return self.AuthOrigin
	}
	return self.ApiOrigin
}

func DefaultT3SidecarSettings() *T3SidecarSettings {
	return &T3SidecarSettings{
		ApiOrigin:           "https://api.sidecart3.example",
		ServiceOriginFormat: "https://%s.sidecart3.example",
		ServiceNames:        []string{"evs", "gkm", "sockets", "dns", "tlsedge", "smtpedge", "mxedge", "mcp"},
		RemoteAddr:          "198.51.100.72:4000",
		MaxLogLevel:         1,
		StateTimeout:        60 * time.Second,
		CloseTimeout:        30 * time.Second,
		SecretAnswerKeys:    []string{"by_client_jwt", "by_jwt", "auth_key", "close"},
	}
}

// The clock a device runs on: the one its own settings name, else the scenario's, else real time.
func (self *T3SidecarSettings) clockFor(device *sidecar.SidecarSettings) sidecar.Clock {
	if device.Clock != nil {
		return device.Clock
	}
	if self.DeviceClock != nil {
		return self.DeviceClock
	}
	return sidecar.RealClock{}
}

// Server's api in process, for a scenario's T3 sidecars and its own calls. Safe for concurrent use.
type T3Api struct {
	// ends with its world
	ctx      context.Context
	settings *T3SidecarSettings
	handler  http.Handler
	capture  *sidecartest.PrivacyCapture
	// what it and its services are serving, which its world waits for as it closes
	calls t3Calls

	stateLock sync.Mutex
	// each credential handed to the capture, so each is added once
	secrets map[string]bool
	// the newest token an enrollment or a mint answered for each client
	clientIdTokens map[server.Id]string
	// each served service origin's handler, by the origin's host (ServeService)
	serviceHostHandlers map[string]http.Handler
	// what serves api's internal gate surface in place of api's own routes there (ServeInternalGate), nil for api's
	internalGateHandler http.Handler
	// what a test puts in front of api's own answer to each request to api (SetApiHook), nil for none
	apiHook T3ApiHook
	// what a test puts on chosen requests to api and to the services (AddFault)
	faults []*T3ApiFaultRun
}

// What a test puts in front of api's handling of each request to api, never a service origin's: given the request and
// serve, which hands it to api's handler and answers api's response, it answers what the caller gets, so a test can
// hold a request, lose it before api sees it, or lose api's answer after api acted, as a dying api host does.
type T3ApiHook func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error)

// Server's api over api's and oauth's routes until ctx ends, its credentials handed to net's capture. settings nil takes
// the defaults.
func NewT3Api(ctx context.Context, net *sidecartest.Net, settings *T3SidecarSettings) *T3Api {
	if settings == nil {
		settings = DefaultT3SidecarSettings()
	}
	return &T3Api{
		ctx:                 ctx,
		settings:            settings,
		handler:             router.NewRouter(ctx, api.Routes()),
		capture:             net.Capture(),
		secrets:             map[string]bool{},
		clientIdTokens:      map[server.Id]string{},
		serviceHostHandlers: map[string]http.Handler{},
	}
}

// The settings T3Api runs with, which its sidecars take their origins from.
func (self *T3Api) Settings() *T3SidecarSettings {
	return self.settings
}

// The origin a sidecar names for service: ServiceOriginFormat with service's name.
func (self *T3Api) ServiceOrigin(service string) string {
	return fmt.Sprintf(self.settings.ServiceOriginFormat, service)
}

// The host of service's origin, lowercased as a request's host is matched, or an error for a service ServiceNames
// does not name or an origin that is no https url with a host.
func (self *T3Api) serviceHost(service string) (string, error) {
	if !slices.Contains(self.settings.ServiceNames, service) {
		return "", fmt.Errorf("%q is no service T3Api serves at an origin (T3SidecarSettings.ServiceNames)", service)
	}
	origin, err := url.Parse(self.ServiceOrigin(service))
	if err != nil || origin.Scheme != "https" || origin.Host == "" {
		return "", fmt.Errorf("the origin of %s, %q, is no https origin", service, self.ServiceOrigin(service))
	}
	return strings.ToLower(origin.Host), nil
}

// Serves service's origin through handler from now on, as the lb routes the service's host to its block (the file's
// header); nil stops serving it, and its origin answers as api does again. A service ServiceNames does not name is
// refused, and so is a second handler for a service already served, which a test stops first.
func (self *T3Api) ServeService(service string, handler http.Handler) error {
	host, err := self.serviceHost(service)
	if err != nil {
		return err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if handler == nil {
		delete(self.serviceHostHandlers, host)
		return nil
	}
	if _, served := self.serviceHostHandlers[host]; served {
		return fmt.Errorf("%s is served already", service)
	}
	self.serviceHostHandlers[host] = handler
	return nil
}

// Serves api's internal gate surface, every path under server.InternalGatePathPrefix, through handler from now on: a
// world's own internal gate routes on its throwaway bearers' digests, as api's are on its vault's verify file, which a
// test's api has none of. nil serves api's own routes there again, which refuse every bearer for want of the file.
func (self *T3Api) ServeInternalGate(handler http.Handler) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.internalGateHandler = handler
}

// Puts hook in front of api's handling of every request to api from now on (T3ApiHook); nil takes it away.
func (self *T3Api) SetApiHook(hook T3ApiHook) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.apiHook = hook
}

// The hook set, nil for none.
func (self *T3Api) currentApiHook() T3ApiHook {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.apiHook
}

// The handler api serves request with: the internal gate's for a path under its prefix while one is set, else api's
// router.
func (self *T3Api) apiHandler(request *http.Request) http.Handler {
	if request.URL != nil && strings.HasPrefix(request.URL.Path, server.InternalGatePathPrefix) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.internalGateHandler != nil {
			return self.internalGateHandler
		}
	}
	return self.handler
}

// The handler serving request's origin, nil for none: an https request to a served service's host.
func (self *T3Api) serviceHandler(request *http.Request) http.Handler {
	if request.URL == nil || request.URL.Scheme != "https" {
		return nil
	}
	host := strings.ToLower(request.URL.Host)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.serviceHostHandlers[host]
}

// A credential the scan looks for, added once.
func (self *T3Api) addSecret(kind string, value string) {
	if value == "" {
		return
	}
	added := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.secrets[value] {
			return false
		}
		self.secrets[value] = true
		return true
	}()
	if added {
		self.capture.AddSecret(kind, []byte(value))
	}
}

// Every credential an answer's JSON carries under one of the secret keys, at any depth.
func (self *T3Api) addAnswerSecrets(route string, answer []byte) {
	var walk func(value any)
	walk = func(value any) {
		switch typed := value.(type) {
		case map[string]any:
			for key, child := range typed {
				if text, ok := child.(string); ok && slices.Contains(self.settings.SecretAnswerKeys, key) {
					self.addSecret(key+" from "+route, text)
					continue
				}
				walk(child)
			}
		case []any:
			for _, child := range typed {
				walk(child)
			}
		}
	}
	var decoded any
	if json.Unmarshal(answer, &decoded) == nil {
		walk(decoded)
	}
	enrolled := &struct {
		ByClientJwt string    `json:"by_client_jwt"`
		ClientId    server.Id `json:"client_id"`
	}{}
	if json.Unmarshal(answer, enrolled) == nil && enrolled.ByClientJwt != "" && enrolled.ClientId != (server.Id{}) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.clientIdTokens[enrolled.ClientId] = enrolled.ByClientJwt
	}
}

// The newest token an enrollment or a mint answered for clientId, "" for none: what a scenario presents to call api as
// that client's sidecar does. A refresh's token, whose answer names no client, is not kept here.
func (self *T3Api) ClientToken(clientId sidecar.Id) string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.clientIdTokens[server.Id(clientId)]
}

// The transport a sidecar's SidecarApi and a scenario's own client send through. See T3Api.
func (self *T3Api) Transport() http.RoundTripper {
	return &t3ApiTransport{api: self}
}

type t3ApiTransport struct {
	api *T3Api
}

func (self *t3ApiTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	host := ""
	if self.api.serviceHandler(request) != nil {
		host = strings.ToLower(request.URL.Host)
	}
	if fault := self.api.takeFault(request, host); fault != nil {
		return fault.carry(request, func() (*http.Response, error) { return self.serve(request) })
	}
	return self.serve(request)
}

// Hands request to its service, or to api. Once the world closed it is refused, as a stopped api's port refuses it: a client
// still ends its contracts then, for some seconds after its own close, and api would answer from the stores the next test
// opens.
func (self *t3ApiTransport) serve(request *http.Request) (*http.Response, error) {
	if self.api.ctx.Err() != nil {
		return nil, fmt.Errorf("%s %s: the api closed with its world", request.Method, request.URL.Path)
	}
	if err := request.Context().Err(); err != nil {
		// net/http's transport sends nothing for a caller that has given up already, as a block's last calls have once it is
		// closed: api's own gate would answer them, after the world took its stand-in away
		if request.Body != nil {
			request.Body.Close()
		}
		return nil, err
	}
	settings := self.api.settings
	if handler := self.api.serviceHandler(request); handler != nil {
		if bearer, ok := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer "); ok {
			self.api.addSecret("a bearer sent to "+request.URL.Host, bearer)
		}
		counted, err := self.api.serviceCall(handler, request)
		if err != nil {
			return nil, err
		}
		return serveServiceRequest(counted, request, settings.RemoteAddr)
	}
	if bearer, ok := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer "); ok {
		self.api.addSecret("a bearer sent to api", bearer)
	}
	var body []byte
	if request.Body != nil {
		var err error
		body, err = io.ReadAll(request.Body)
		request.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	serve := func() (*http.Response, error) {
		// counted here rather than around the hook, which may hold a call that api never sees
		end, err := self.api.calls.begin(t3ApiCallName(request))
		if err != nil {
			return nil, err
		}
		defer end()
		servedCtx, endServed := t3ServedContext(request.Context())
		defer endServed()
		served := httptest.NewRequestWithContext(servedCtx, request.Method, request.URL.RequestURI(), bytes.NewReader(body))
		served.Header = request.Header.Clone()
		served.RemoteAddr = settings.RemoteAddr
		recorder := httptest.NewRecorder()
		self.api.apiHandler(request).ServeHTTP(recorder, served)
		route := request.Method + " " + request.URL.Path
		self.api.addAnswerSecrets(route, recorder.Body.Bytes())
		if settings.ApiTee != nil {
			settings.ApiTee(request, body, recorder.Code, bytes.Clone(recorder.Body.Bytes()))
		}
		response := recorder.Result()
		response.Request = request
		if settings.DateAnswers && response.Header.Get("Date") == "" {
			// the recorder leaves out the one header net/http's own server adds
			response.Header.Set("Date", server.NowUtc().Format(http.TimeFormat))
		}
		return response, nil
	}
	if hook := self.api.currentApiHook(); hook != nil {
		// the hook reads the body again from its own copy
		request.Body = io.NopCloser(bytes.NewReader(body))
		return hook(request, serve)
	}
	return serve()
}

// One request through api as a scenario sends it: its status and body. authorization "" sends none.
func (self *T3Api) Call(ctx context.Context, method string, path string, authorization string, body any) (int, []byte, error) {
	var bodyReader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		bodyReader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, self.settings.ApiOrigin+path, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := self.Transport().RoundTrip(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	return response.StatusCode, answer, err
}

// A T3 sidecar's host: its instance's store, a memory key store, no token source, and no credential store of this
// machine's.
type t3SidecarHost struct {
	store    sidecar.SidecarStore
	keyStore sidecar.SidecarKeyStore
	owner    *T3Sidecar
}

func (self *t3SidecarHost) Store() sidecar.SidecarStore {
	return self.store
}

func (self *t3SidecarHost) KeyStore() sidecar.SidecarKeyStore {
	return self.keyStore
}

func (self *t3SidecarHost) TokenSource() sidecar.SidecarTokenSource {
	return nil
}

// See sidecar.HumanInputProvider. None until SetHumanInputs gives it a queue.
func (self *t3SidecarHost) HumanInputFor(owner *sidecar.Sidecar) *sidecar.HumanInput {
	return self.owner.humanInputs.Load().HumanInputFor(owner)
}

// See sidecar.DaemonHumanInputHost.
func (self *t3SidecarHost) DaemonHumanInputs() *sidecar.DaemonHumanInputs {
	return self.owner.humanInputs.Load()
}

// None (sidecar.SidecarHostCredentialScanner), so the build machine's own app state never decides a run.
func (self *t3SidecarHost) HostCredentialStores() []sidecar.SidecarHostCredentialStore {
	return nil
}

// T3Api for a sidecar's requests and server's exchange for its clients.
type t3SidecarPlatform struct {
	api      *T3Api
	exchange *exchangePlatform
	// what the device's client generations dial the exchange with, nil for the exchange's own; a device on a link of its
	// own has one (T3DeviceLink)
	clientStrategy *connect.ClientStrategy
}

func (self *t3SidecarPlatform) ApiTransport() http.RoundTripper {
	return self.api.Transport()
}

// See T3SidecarSettings.ComputeTransport, and sidecar.SidecarComputePlatform for what nil means.
func (self *t3SidecarPlatform) ComputeTransport() http.RoundTripper {
	if transport := self.api.settings.ComputeTransport; transport != nil {
		return transport(self.api)
	}
	return nil
}

// One generation's client on server's exchange: the generation's own client id, settings and token, loopback ICE
// alone, server's controller as its control, readied as connect's platform readies one (args.ApplyProvide), and an h1
// transport to server's handler, which checks the token. See sidecar.SidecarPlatform.
func (self *t3SidecarPlatform) OpenClient(ctx context.Context, args *sidecar.SidecarPlatformClientArgs) (*sidecar.SidecarPlatformClient, error) {
	clientSettings := *args.ClientSettings
	if clientSettings.WebRtcSettings != nil {
		webRtcSettings := *clientSettings.WebRtcSettings
		webRtcSettings.IceServerUrls = nil
		webRtcSettings.IceServerPoolUrls = nil
		webRtcSettings.UseLoopbackOnlyIceInterfaces = true
		clientSettings.WebRtcSettings = &webRtcSettings
	}
	// as connect.NewOperatorClientSettings gives a device's client, so a peer called while it joins, whose first
	// contract carries no key, is verified once server holds its key
	clientSettings.EncryptionSettings = self.exchange.readingPeerKeys(clientSettings.EncryptionSettings)
	client := connect.NewClient(
		ctx,
		args.ClientId,
		&controllerOutOfBandControl{
			ctx:                     self.exchange.ctx,
			clientId:                server.Id(args.ClientId),
			contractManagerSettings: clientSettings.ContractManagerSettings,
			calls:                   &self.exchange.calls,
		},
		&clientSettings,
	)
	// a kept identity's keys, and the modes the opener asked for, before the transport, the client's only way in, exists
	args.ApplyProvide(client)
	transportSettings := *args.PlatformTransportSettings
	// no dns carrier, as the exchange's own clients dial none
	transportSettings.DnsPort = 0
	clientStrategy := self.clientStrategy
	if clientStrategy == nil {
		clientStrategy = self.exchange.clientStrategy
	}
	transport := connect.NewPlatformTransportWithTargetMode(
		ctx,
		clientStrategy,
		client.RouteManager(),
		self.exchange.platformUrl,
		args.Auth,
		connect.TransportModeH1,
		&transportSettings,
	)
	return &sidecar.SidecarPlatformClient{
		Client:  client,
		SetAuth: transport.SetAuth,
		Connected: func() (bool, <-chan struct{}) {
			// armed first, as ConnectedNotify asks
			notify := transport.ConnectedNotify()
			return transport.IsConnected(), notify
		},
		CloseAndWait: func(ctx context.Context) error {
			client.Cancel()
			transportErr := transport.CloseAndWait(ctx)
			clientErr := client.CloseAndWait(ctx)
			if transportErr != nil {
				return transportErr
			}
			return clientErr
		},
	}, nil
}

// The logger of the Net's capture up to a verbosity, each line also told to the api's LogTee and each error to its
// ErrorTee, where they are set. It holds both weakly: who still reads a line holds the Net or the world the tees belong
// to, and a sidecar's instance, which a cleanup of the runtime may hold as the instance leads to the cleanup's own
// object through this logger, would keep every closed world for the life of the process.
type t3SidecarLogger struct {
	name     string
	capture  weak.Pointer[sidecartest.PrivacyCapture]
	api      weak.Pointer[T3Api]
	maxLevel int32
}

// The capture's logger, which takes nothing once nobody holds the capture.
func (self *t3SidecarLogger) captured() sidecar.Logger {
	if capture := self.capture.Value(); capture != nil {
		return capture.Logger("sidecar " + self.name)
	}
	return sidecar.NewNoopLogger()
}

func (self *t3SidecarLogger) told(line string) {
	if api := self.api.Value(); api != nil && api.settings.LogTee != nil {
		api.settings.LogTee(self.name, line)
	}
}

func (self *t3SidecarLogger) Info(args ...any) {
	self.captured().Info(args...)
	self.told(fmt.Sprint(args...))
}

func (self *t3SidecarLogger) Infof(format string, args ...any) {
	self.captured().Infof(format, args...)
	self.told(fmt.Sprintf(format, args...))
}

func (self *t3SidecarLogger) Warningf(format string, args ...any) {
	self.captured().Warningf(format, args...)
	self.told(fmt.Sprintf(format, args...))
}

func (self *t3SidecarLogger) Errorf(format string, args ...any) {
	self.captured().Errorf(format, args...)
	self.told(fmt.Sprintf(format, args...))
	if api := self.api.Value(); api != nil && api.settings.ErrorTee != nil {
		api.settings.ErrorTee(self.name, fmt.Sprintf(format, args...))
	}
}

func (self *t3SidecarLogger) V(level int32) sidecar.Verbose {
	if self.maxLevel < level {
		return sidecar.NewNoopLogger().V(level)
	}
	return &t3SidecarVerbose{Verbose: self.captured().V(level), logger: self}
}

// A verbosity of the capture's whose lines are told to the tee too.
type t3SidecarVerbose struct {
	sidecar.Verbose
	logger *t3SidecarLogger
}

func (self *t3SidecarVerbose) Info(args ...any) {
	self.Verbose.Info(args...)
	if self.Verbose.Enabled() {
		self.logger.told(fmt.Sprint(args...))
	}
}

func (self *t3SidecarVerbose) Infof(format string, args ...any) {
	self.Verbose.Infof(format, args...)
	if self.Verbose.Enabled() {
		self.logger.told(fmt.Sprintf(format, args...))
	}
}

// Server's exchange for a scenario's T3 sidecars, until ctx ends or the returned close. Needs server's schema and the
// private stores, as a T3 Net with clients does.
func NewT3SidecarExchange(ctx context.Context, t testing.TB, settings *ExchangeSettings) (*T3SidecarExchange, error) {
	if settings == nil {
		settings = DefaultExchangeSettings()
	}
	platform, err := newExchangePlatform(ctx, t, settings)
	if err != nil {
		return nil, err
	}
	return &T3SidecarExchange{platform: platform}, nil
}

// Server's exchange as T3 sidecars dial it.
type T3SidecarExchange struct {
	platform *exchangePlatform
	// a Net's own platform, which the Net closes (NewT3WorldOn)
	shared bool
}

// Closes the exchange, its handler and its http server, unless it is a Net's own platform, which the Net closes. Every
// sidecar on it is closed first.
func (self *T3SidecarExchange) Close() {
	if self.shared {
		return
	}
	self.platform.Close()
}

// The url a client's platform transport dials: the exchange's connect handler on its loopback listener.
func (self *T3SidecarExchange) PlatformUrl() string {
	return self.platform.platformUrl
}

// One sidecar on T3: its Sidecar, its instance and what ends them, and the store and key store its instance keeps,
// which Restart starts a new Sidecar on.
type T3Sidecar struct {
	Name     string
	Settings *sidecar.SidecarSettings

	t3Settings *T3SidecarSettings
	// the context each run of the sidecar derives from
	ctx       context.Context
	backend   sidecar.SidecarStoreBackend
	keyStore  sidecar.SidecarKeyStore
	closeOnce sync.Once
	// where its runs ask the person for private input, nil for a device with no dialog
	humanInputs atomic.Pointer[sidecar.DaemonHumanInputs]

	stateLock sync.Mutex
	running   *sidecar.Sidecar
	instance  *sidecar.SidecarInstance
	cancel    context.CancelFunc
	closed    bool
}

// A running sidecar named name on its own instance, Unenrolled, its api T3Api and its clients on exchange.
// settings nil takes DefaultSidecarSettings; either way what ties it to T3 is set here. The caller closes it.
func StartT3Sidecar(ctx context.Context, net *sidecartest.Net, name string, t3Api *T3Api, exchange *T3SidecarExchange, settings *sidecar.SidecarSettings) (*T3Sidecar, error) {
	if settings == nil {
		settings = sidecar.DefaultSidecarSettings()
	}
	t3Settings := t3Api.settings
	settings.ApiUrl = t3Settings.ApiOrigin
	settings.AuthUrl = t3Settings.authOrigin()
	settings.PlatformUrl = exchange.platform.platformUrl
	settings.EvsUrl = t3Api.ServiceOrigin("evs")
	settings.GkmUrl = t3Api.ServiceOrigin("gkm")
	settings.SocketsUrl = t3Api.ServiceOrigin("sockets")
	settings.DnsUrl = t3Api.ServiceOrigin("dns")
	settings.Clock = t3Settings.clockFor(settings)
	if settings.FileDocuments == nil {
		// as ur's daemon and the apps set it: pictures, workbooks and documents are files of a kind of their own
		settings.FileDocuments = filedoc.NewTools(nil)
	}
	logger := &t3SidecarLogger{name: name, capture: weak.Make(net.Capture()), api: weak.Make(t3Api), maxLevel: t3Settings.MaxLogLevel}
	settings.Log = logger
	settings.KeychainSettings.AutoLockTimeout = 0
	if settings.Ingest.Processes == nil {
		// The device lives in the test's program, which plays the person at the top of whatever calls the device. A program
		// that the test starts for an agent is below it, and is still taken for that agent's.
		settings.Ingest.Processes = sidecartest.ProcessesFrom(os.Getpid())
	}
	platform := &t3SidecarPlatform{api: t3Api, exchange: exchange.platform}
	if linked, ok := settings.Connect.Platform.(*t3LinkPlatform); ok {
		settings.Connect.Platform = linked.over(platform)
	} else {
		settings.Connect.Platform = platform
	}

	var backend sidecar.SidecarStoreBackend
	if t3Settings.StoreBackendForDevice != nil {
		var err error
		backend, err = t3Settings.StoreBackendForDevice(name)
		if err != nil {
			return nil, fmt.Errorf("open %s's store medium: %w", name, err)
		}
	}
	if backend == nil {
		backend = sidecar.NewSidecarMemoryBackend()
	}
	started := &T3Sidecar{
		Name:       name,
		Settings:   settings,
		t3Settings: t3Settings,
		ctx:        ctx,
		backend:    backend,
		keyStore:   sidecar.NewSidecarMemoryKeyStore(),
	}
	running, instance, cancel, err := started.start(nil)
	if err != nil {
		return nil, err
	}
	started.running, started.instance, started.cancel = running, instance, cancel
	return started, nil
}

// One run: an instance on the kept store and key store, unlocked, and a Sidecar on it, of networkId's network where
// the sidecar enrolled in one (a restart's), else of none until it enrolls.
func (self *T3Sidecar) start(networkId *sidecar.Id) (*sidecar.Sidecar, *sidecar.SidecarInstance, context.CancelFunc, error) {
	runCtx, cancel := context.WithCancel(self.ctx)
	instance, err := sidecar.NewSidecarInstance(runCtx, &sidecar.SidecarInstanceArgs{
		Backend:  self.backend,
		KeyStore: self.keyStore,
		Settings: self.Settings,
	})
	if err != nil {
		cancel()
		return nil, nil, nil, err
	}
	if err := instance.Unlock(nil); err != nil {
		instance.Close()
		cancel()
		return nil, nil, nil, err
	}
	running, err := sidecar.NewSidecar(runCtx, &t3SidecarHost{store: instance.Store(networkId), keyStore: self.keyStore, owner: self}, nil, self.Settings)
	if err != nil {
		instance.Close()
		cancel()
		return nil, nil, nil, err
	}
	if eventTee := self.t3Settings.EventTee; eventTee != nil {
		// for the run's life: the callback ends with the sidecar it is on
		running.AddEventCallback(func(event sidecar.SidecarEvent) { eventTee(self.Name, event) })
	}
	return running, instance, cancel, nil
}

// Has the sidecar's runs ask for private input through inputs from now on, as ur daemon's host does: a daemon that serves
// sidecar.DaemonHumanInputMethods for it then shows the requests in ur harness. Without it no device of the tier has a
// dialog, and a call with a stand-in is refused.
func (self *T3Sidecar) SetHumanInputs(inputs *sidecar.DaemonHumanInputs) {
	self.humanInputs.Store(inputs)
}

// The running Sidecar.
func (self *T3Sidecar) Sidecar() *sidecar.Sidecar {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.running
}

// Ends the running Sidecar and its instance, as a crash or a restart of its host ends a daemon, and starts a new one on
// the same store and key store, which keep its enrollment, keys and anchor, waiting until it is Online again: a
// device restart keeping its store. Nothing else may use the sidecar meanwhile. Refused once Close ran.
func (self *T3Sidecar) Restart(ctx context.Context) error {
	running, instance, cancel, closed := func() (*sidecar.Sidecar, *sidecar.SidecarInstance, context.CancelFunc, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.running, self.instance, self.cancel, self.closed
	}()
	if closed {
		return fmt.Errorf("%s has closed", self.Name)
	}
	// the network the sidecar enrolled in, whose store the new run opens
	var networkId *sidecar.Id
	if identity := running.Identity(); identity != nil {
		id := identity.NetworkId
		networkId = &id
	}
	closeCtx, closeCancel := context.WithTimeout(ctx, self.t3Settings.CloseTimeout)
	running.CloseAndWait(closeCtx)
	closeCancel()
	instance.Close()
	cancel()
	nextRunning, nextInstance, nextCancel, err := self.start(networkId)
	if err != nil {
		return fmt.Errorf("%s's restart: %w", self.Name, err)
	}
	restarted := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.closed {
			return false
		}
		self.running, self.instance, self.cancel = nextRunning, nextInstance, nextCancel
		return true
	}()
	if !restarted {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), self.t3Settings.CloseTimeout)
		defer closeCancel()
		nextRunning.CloseAndWait(closeCtx)
		nextInstance.Close()
		nextCancel()
		return fmt.Errorf("%s closed during its restart", self.Name)
	}
	return self.AwaitState(ctx, sidecar.SidecarStateOnline)
}

// Waits until the sidecar's state is state, or StateTimeout passes.
func (self *T3Sidecar) AwaitState(ctx context.Context, state sidecar.SidecarState) error {
	ctx, cancel := context.WithTimeout(ctx, self.t3Settings.StateTimeout)
	defer cancel()
	changed := make(chan struct{}, 1)
	// subscribed before the read, so a move between them wakes the wait
	running := self.Sidecar()
	remove := running.AddEventCallback(func(event sidecar.SidecarEvent) {
		if event.Kind != sidecar.SidecarEventState {
			return
		}
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	defer remove()
	for {
		status := running.Status()
		if status.State == state {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s is %s (%s), not %s: %w", self.Name, status.State, status.Reason, state, ctx.Err())
		case <-changed:
		}
	}
}

// Enrolls from credential, which Enroll erases, and waits until the sidecar is Online on server's exchange.
func (self *T3Sidecar) EnrollOnline(ctx context.Context, credential *sidecar.SidecarEnrollCredential) error {
	if err := self.AwaitState(ctx, sidecar.SidecarStateUnenrolled); err != nil {
		return err
	}
	if err := self.Sidecar().Enroll(ctx, credential); err != nil {
		return fmt.Errorf("%s did not enroll: %w", self.Name, err)
	}
	return self.AwaitState(ctx, sidecar.SidecarStateOnline)
}

// Ends the sidecar, waiting for its generation, and its instance. Safe to call again.
func (self *T3Sidecar) Close() {
	self.closeOnce.Do(func() {
		running, instance, cancel := func() (*sidecar.Sidecar, *sidecar.SidecarInstance, context.CancelFunc) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.closed = true
			return self.running, self.instance, self.cancel
		}()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), self.t3Settings.CloseTimeout)
		defer closeCancel()
		running.CloseAndWait(closeCtx)
		instance.Close()
		cancel()
	})
}
