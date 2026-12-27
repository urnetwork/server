//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A front, its issuer and its service on one clock a case moves: how long a visitor's token lives, and what it is
// used again for.
package sidecare2e

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	merge9ClockHost   = "room.clock.example"
	merge9ClockIssuer = "https://issuer.example"
)

// The endpoint's publish, until its rule ends.
type merge9ClockPolicy struct {
	expires time.Time
}

// The one grant, until it ends.
func (self *merge9ClockPolicy) PublishGrant(name string, host string, now time.Time) *sidecar.TlsPublishGrant {
	if !now.Before(self.expires) {
		return nil
	}
	return &sidecar.TlsPublishGrant{
		GrantIds: [][]byte{[]byte("room")}, Audience: protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS, AppMode: protocol.AclAppMode_ACL_APP_MODE_HTTP,
		OpenRoutes: true, Expires: self.expires,
	}
}

// No signer has a grant of its own.
func (self *merge9ClockPolicy) PublishGrantOf(signerId sidecar.Id, grantId []byte, name string, host string, now time.Time) *sidecar.TlsPublishGrant {
	return nil
}

// The policy knows no member.
func (self *merge9ClockPolicy) MemberActive(memberId sidecar.Id, now time.Time) bool { return false }

// The policy knows no device's key.
func (self *merge9ClockPolicy) IdentityKey(sidecarId sidecar.Id) []byte { return nil }

// The policy knows no device's consent.
func (self *merge9ClockPolicy) DeviceConsented(sidecarId sidecar.Id, memberId sidecar.Id, now time.Time) bool {
	return false
}

// The device's keychain for one front, in memory.
type merge9ClockSecrets struct {
	values sync.Map
}

// The value kept under name, or ErrSidecarStoreAbsent.
func (self *merge9ClockSecrets) Get(name string) ([]byte, error) {
	value, ok := self.values.Load(name)
	if !ok {
		return nil, sidecar.ErrSidecarStoreAbsent
	}
	return []byte(value.(string)), nil
}

// Keeps the value in memory.
func (self *merge9ClockSecrets) Put(name string, value []byte) error {
	self.values.Store(name, string(value))
	return nil
}

// A name that is absent is no error.
func (self *merge9ClockSecrets) Delete(name string) error {
	self.values.Delete(name)
	return nil
}

// The names that begin with prefix.
func (self *merge9ClockSecrets) List(prefix string) ([]string, error) {
	names := []string{}
	self.values.Range(func(name, _ any) bool {
		if strings.HasPrefix(name.(string), prefix) {
			names = append(names, name.(string))
		}
		return true
	})
	return names, nil
}

// The front's end of a visitor's connection.
type merge9ClockStream struct {
	*net.TCPConn
}

// Drops the connection at once, as a reset stream does.
func (self *merge9ClockStream) Reset(protocol.StreamResetCode) error {
	return errors.Join(self.TCPConn.SetLinger(0), self.TCPConn.Close())
}

// The issuer, as the front's own client reaches it.
type merge9ClockTransport func(*http.Request) (*http.Response, error)

// See http.RoundTripper.
func (self merge9ClockTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return self(request)
}

// One front and what stands around it.
type merge9Clock struct {
	clock    *sidecartest.FakeClock
	listener *sidecar.TlsFrontTestListener
	edgeId   sidecar.Id
	policy   *merge9ClockPolicy
	service  *mergeTlsService
	visitors *sidecar.TlsVisitorService
	roots    *x509.CertPool
	idKey    *oauth.SignerKey
	// the next sign-in's nonce and whom the issuer names
	nonce  string
	signIn *merge9ClockVisitor
	origin *url.URL
}

// Someone the issuer names, from the client of an app where client is not zero.
type merge9ClockVisitor struct {
	userId, networkId, client sidecar.Id
	browser                   *http.Client
}

// A publishing device whose grants and sessions end on a clock of the case's own.
func newMerge9Clock(t testing.TB, start time.Time, grantLife, sessionLife time.Duration) *merge9Clock {
	t.Helper()
	state := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	networkId := sidecar.NewId()
	self := &merge9Clock{
		clock: sidecartest.NewFakeClock(start), edgeId: sidecar.NewId(), policy: &merge9ClockPolicy{expires: start.Add(grantLife)},
		service: startMergeTlsService(t), idKey: oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetId), roots: x509.NewCertPool(),
		origin: &url.URL{Scheme: "https", Host: merge9ClockHost},
	}
	self.listener = sidecar.NewTlsFrontTestListener(self.edgeId)
	authority, authorityKey := userSdkWorldAuthority(t)
	self.roots.AddCert(authority)
	certificate, _ := signS12SdkCertificate(t, map[string]bool{merge9ClockHost: true}, authority, authorityKey)
	address := strings.TrimPrefix(self.service.server.URL, "http://")
	self.visitors = &sidecar.TlsVisitorService{Directory: filepath.Join(state, "tls", networkId.String()), Name: "tls/443/room", LocalAddress: address, Origin: self.origin.String()}
	self.service.verifyWith(self.visitors)
	self.service.clock = self.clock.Now
	settings := sidecar.DefaultTlsFrontSettings()
	settings.TargetProbeInterval, settings.SessionLifetime = 0, sessionLife
	front, err := sidecar.NewTlsFront(t.Context(), &sidecar.TlsFrontArgs{
		Settings: settings, Listener: self.listener, NetworkId: networkId, SidecarId: sidecar.NewId(), Policy: self.policy,
		Target: &sidecar.TlsFrontTarget{Name: "tls/443/room", ServerNames: []string{merge9ClockHost}, AppMode: "http", LocalAddress: address, Routes: []sidecar.AclTlsRoute{
			{Prefix: "/", Mode: sidecar.AclTlsRouteModeRequired}, {Prefix: "/news", Mode: sidecar.AclTlsRouteModeOptional},
		}},
		Certificate: func(string) (*tls.Certificate, error) { return &certificate, nil },
		Secrets:     &merge9ClockSecrets{}, VisitorTokenDirectory: self.visitors.Directory,
		IssuerUrl: merge9ClockIssuer, IssuerClient: &http.Client{Transport: merge9ClockTransport(self.issue)}, Clock: self.clock,
		Limits: func(context.Context) (*sidecar.QuotaLimits, error) { return &sidecar.QuotaLimits{Tier: "pro"}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { front.Close() })
	return self
}

// The issuer's answer for the visitor that signs in now.
func (self *merge9Clock) issue(request *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	switch request.URL.Path {
	case "/.well-known/ur/id-jwks.json":
		json.NewEncoder(w).Encode(&oauth.PublicJwksDocument{Issuer: merge9ClockIssuer, Keys: []*oauth.Jwk{oauth.NewSignerPairJwk(self.idKey.PairPublicKey())}})
	case "/oauth/token":
		now := self.clock.Now()
		claims := map[string]any{
			"iss": merge9ClockIssuer, "aud": self.origin.String(), "sub": self.signIn.userId.String(), "nonce": self.nonce, "iat": now.Unix(),
			"exp": now.Add(time.Minute).Unix(), "network_id": self.signIn.networkId.String(), "network_name": "visitor",
		}
		if self.signIn.client != (sidecar.Id{}) {
			claims["ur_client_id"] = self.signIn.client.String()
		}
		payload, err := json.Marshal(claims)
		if err != nil {
			return nil, err
		}
		head, err := json.Marshal(map[string]string{"alg": self.idKey.Alg, "kid": self.idKey.Kid, "typ": "JWT"})
		if err != nil {
			return nil, err
		}
		input := base64.RawURLEncoding.EncodeToString(head) + "." + base64.RawURLEncoding.EncodeToString(payload)
		signature, err := sidecar.SignTokenPair(&sidecar.TokenPairPrivateKey{Rsa: self.idKey.RsaKey, MlDsa: self.idKey.MlDsaKey}, []byte(input))
		if err != nil {
			return nil, err
		}
		json.NewEncoder(w).Encode(map[string]string{"id_token": input + "." + base64.RawURLEncoding.EncodeToString(signature)})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
	return w.Result(), nil
}

// A visitor's connection, whose front gets it as tlsedge opens it.
func (self *merge9Clock) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	pair, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer pair.Close()
	visitor, err := (&net.Dialer{}).DialContext(ctx, "tcp", pair.Addr().String())
	if err != nil {
		return nil, err
	}
	edge, err := pair.Accept()
	if err != nil {
		return nil, errors.Join(err, visitor.Close())
	}
	expireTimeMillis := uint64(self.policy.expires.UnixMilli())
	connectionId := sidecar.NewId()
	metadata, err := proto.Marshal(&protocol.TlsEdgeOpen{
		ClientIp: []byte{203, 0, 113, 9}, ClientPort: 50443, ServerName: merge9ClockHost, ConnectionId: connectionId.Bytes(), ExpireTimeMillis: expireTimeMillis,
	})
	if err != nil {
		return nil, err
	}
	if !self.listener.Deliver(&merge9ClockStream{TCPConn: edge.(*net.TCPConn)}, &protocol.SocketTicket{DialerNetworkId: self.edgeId.Bytes(), GrantExpireTimeMillis: expireTimeMillis}, metadata) {
		return nil, errors.Join(errors.New("the front takes no connection"), visitor.Close(), edge.Close())
	}
	conn := tls.Client(visitor, &tls.Config{RootCAs: self.roots, ServerName: merge9ClockHost, MinVersion: tls.VersionTLS13})
	if err := conn.HandshakeContext(ctx); err != nil {
		return nil, errors.Join(err, visitor.Close())
	}
	return conn, nil
}

// A person of an account of their own.
func (self *merge9Clock) visitor(t testing.TB, client sidecar.Id) *merge9ClockVisitor {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	// each visit on a connection of its own, since the front's own bounds on one run on the case's clock
	return &merge9ClockVisitor{userId: sidecar.NewId(), networkId: sidecar.NewId(), client: client, browser: &http.Client{
		Jar: jar, Transport: &http.Transport{DialTLSContext: self.dial, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Opens a page as the visitor's browser navigates to it.
func (self *merge9Clock) get(ctx context.Context, visitor *merge9ClockVisitor, path string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, self.origin.String()+path, nil)
	if err != nil {
		return nil, err
	}
	mergeTlsNavigation("none")(request)
	response, err := visitor.browser.Do(request)
	if err != nil {
		return nil, err
	}
	return response, response.Body.Close()
}

// Signs visitor in, on the session the case's clock ends.
func (self *merge9Clock) enter(ctx context.Context, t testing.TB, visitor *merge9ClockVisitor) {
	t.Helper()
	asked, err := self.get(ctx, visitor, "/")
	if err != nil {
		t.Fatal(err)
	}
	login, err := asked.Location()
	if err != nil || asked.StatusCode != http.StatusFound || login.Scheme+"://"+login.Host != merge9ClockIssuer {
		t.Fatalf("the front does not ask for a sign-in: status %d, %v", asked.StatusCode, err)
	}
	self.nonce, self.signIn = login.Query().Get("nonce"), visitor
	callback, err := self.get(ctx, visitor, oauth.EdgeCallbackPath+"?"+url.Values{"code": {"fixture"}, "state": {login.Query().Get("state")}, "iss": {merge9ClockIssuer}}.Encode())
	if err != nil || callback.StatusCode != http.StatusFound || callback.Header.Get("Location") != "/" {
		t.Fatalf("the callback opened no session: %v, %+v", err, callback)
	}
}

// Visits path as visitor: the one token the service got and trusts at the clock's time.
func (self *merge9Clock) token(ctx context.Context, t testing.TB, visitor *merge9ClockVisitor, path string) *mergeTlsRequest {
	t.Helper()
	response, err := self.get(ctx, visitor, path)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("%s at %s: %v, %+v", path, self.clock.Now(), err, response)
	}
	request := self.service.only(t, "on "+path)
	if request.visitor == nil {
		t.Fatalf("%s at %s: the service got no token it trusts", path, self.clock.Now())
	}
	return request
}

// A token is one session's, one minute's and one kind of route's, lives five minutes at most, and never past the
// session or the publish it came from.
func merge9ClockCase(ctx context.Context, t testing.TB) {
	t.Helper()
	const grantLife, sessionLife = 50 * time.Minute, 20 * time.Minute
	start := time.Now().UTC().Truncate(time.Minute).Add(10 * time.Second)
	self := newMerge9Clock(t, start, grantLife, sessionLife)
	ann, bob := self.visitor(t, sidecar.Id{}), self.visitor(t, sidecar.NewId())
	self.enter(ctx, t, ann)
	self.enter(ctx, t, bob)
	verify := func(token *mergeTlsRequest) error {
		_, err := self.visitors.VerifyVisitorToken(token.bearer, self.clock.Now())
		return err
	}

	first := self.token(ctx, t, ann, "/")
	if claims := first.visitor; claims.ClientId != "" || claims.Subject != ann.userId.String() || claims.NetworkId != ann.networkId.String() ||
		claims.Issuer != self.origin.String() || claims.Audience != claims.Issuer || claims.IssuedAt != start.Unix() || claims.ExpireAt != start.Add(5*time.Minute).Unix() {
		t.Errorf("a browser's token: %+v", claims)
	}
	app := self.token(ctx, t, bob, "/")
	if claims := app.visitor; claims.ClientId != bob.client.String() || claims.Subject != bob.userId.String() {
		t.Errorf("the token of a sign-in from an app: %+v", claims)
	}
	optional := self.token(ctx, t, ann, "/news")
	if first.visitor.Route != "required" || optional.visitor.Route != "optional" || first.bearer == optional.bearer || first.bearer == app.bearer {
		t.Error("two sessions or two kinds of route share a token")
	}
	self.clock.AdvanceTo(start.Add(49 * time.Second))
	if again := self.token(ctx, t, ann, "/elsewhere"); again.bearer != first.bearer {
		t.Error("a session gets two tokens in one minute")
	}
	if again := self.token(ctx, t, ann, "/news/more"); again.bearer != optional.bearer {
		t.Error("a session gets two tokens in one minute on its optional routes")
	}
	self.clock.AdvanceTo(start.Add(50 * time.Second))
	next := self.token(ctx, t, ann, "/")
	if next.bearer == first.bearer || next.visitor.IssuedAt != start.Add(50*time.Second).Unix() {
		t.Errorf("a new minute uses the last one's token: %+v", next.visitor)
	}

	self.clock.AdvanceTo(start.Add(5*time.Minute - time.Second))
	if err := verify(first); err != nil {
		t.Errorf("a token a second before its end: %v", err)
	}
	self.clock.AdvanceTo(start.Add(5 * time.Minute))
	if err := verify(first); !errors.Is(err, sidecar.ErrTlsVisitorToken) {
		t.Errorf("a token five minutes old: %v", err)
	}
	if err := verify(next); err != nil {
		t.Errorf("the next minute's token: %v", err)
	}

	ends := func(what string, end time.Time) {
		t.Helper()
		self.clock.AdvanceTo(end.Add(-90 * time.Second))
		last := self.token(ctx, t, ann, "/")
		if last.visitor.ExpireAt != end.Unix() {
			t.Errorf("a token made 90 seconds before %s ends at %s, want %s", what, time.Unix(last.visitor.ExpireAt, 0).UTC(), end)
		}
		self.clock.AdvanceTo(end.Add(-time.Second))
		self.token(ctx, t, ann, "/")
		if err := verify(last); err != nil {
			t.Errorf("a token a second before %s: %v", what, err)
		}
		self.clock.AdvanceTo(end)
		if err := verify(last); !errors.Is(err, sidecar.ErrTlsVisitorToken) {
			t.Errorf("a token at %s: %v", what, err)
		}
	}
	ends("the session's end", start.Add(sessionLife))
	if response, err := self.get(ctx, ann, "/"); err != nil || response.StatusCode != http.StatusFound {
		t.Errorf("a session that ended on a required route: %v, %+v", err, response)
	}
	self.service.requireNone(t, "from a session that ended")
	if response, err := self.get(ctx, ann, "/news"); err != nil || response.StatusCode != http.StatusOK {
		t.Errorf("a session that ended on an optional route: %v, %+v", err, response)
	}
	if request := self.service.only(t, "from a session that ended"); request.bearer != "" {
		t.Error("a session that ended still sends a token")
	}

	self.clock.AdvanceTo(start.Add(grantLife - 10*time.Minute))
	self.enter(ctx, t, ann)
	ends("the publish's end", start.Add(grantLife))
	for _, path := range []string{"/", "/news"} {
		if response, err := self.get(ctx, ann, path); err == nil && response.StatusCode < 400 {
			t.Errorf("%s of a publish that ended answers %d", path, response.StatusCode)
		}
	}
	self.service.requireNone(t, "through a publish that ended")
	if entries, err := filepath.Glob(filepath.Join(self.visitors.Directory, "visitor-v1", "*", "current")); err != nil || len(entries) != 0 {
		t.Errorf("a publish that ended leaves its key: %v, %v", entries, err)
	}
}
