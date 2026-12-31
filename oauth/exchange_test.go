package oauth

// The token exchange (exchange.go; §7.8, §22.5's §7 row). The issuer and the
// signer keys are the test's own; the client token is signed with the local
// vault key; the exchange's reads of the database are replaced, so what is
// tested is the exchange's own rules. Tests that spend a proof's jti read
// Redis.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A sidecar's client, its token and its ClientKey, with the exchange's reads
// answering for it.
type exchangeFixture struct {
	networkId    server.Id
	userId       server.Id
	clientId     server.Id
	sidecarId    server.Id
	token        string
	privateKey   ed25519.PrivateKey
	jti          int
	logStateLock sync.Mutex
	logged       []string
}

// The token-format fixture's client is admitted and holds an empty grant.
type exchangeTestAdmission struct{}

func (exchangeTestAdmission) Grant(context.Context, *ExchangeScopeRequest) (*ExchangeScopeGrant, error) {
	return &ExchangeScopeGrant{}, nil
}

func newExchangeFixture(t testing.TB) *exchangeFixture {
	t.Helper()
	installTestSignerKeys(t)
	t.Cleanup(SetExchangeScopeSource(exchangeTestAdmission{}))
	t.Setenv("WARP_DOMAIN", "exchange.example")
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	network := session.NewByJwt(server.NewId(), server.NewId(), "exchange-test", false, false)
	clientId := server.NewId()
	client := network.Client(server.NewId(), clientId)
	client.SetStrictExp(true)
	self := &exchangeFixture{
		networkId:  network.NetworkId,
		userId:     network.UserId,
		clientId:   clientId,
		sidecarId:  server.NewId(),
		token:      client.Testing_Sign(),
		privateKey: privateKey,
	}

	previousValidate := exchangeValidateClient
	previousProofKey := exchangeProofKey
	previousSidecarId := exchangeClientSidecarId
	previousSubject := exchangeClientSubject
	previousLogf := exchangeLogf
	exchangeValidateClient = func(ctx context.Context, byJwt *session.ByJwt) error {
		return nil
	}
	exchangeProofKey = func(ctx context.Context, clientId server.Id) (ed25519.PublicKey, error) {
		if clientId != self.clientId {
			return nil, errors.New("no key")
		}
		return publicKey, nil
	}
	exchangeClientSidecarId = func(ctx context.Context, networkId server.Id, clientId server.Id) *server.Id {
		return &self.sidecarId
	}
	exchangeClientSubject = func(ctx context.Context, networkId server.Id, clientId server.Id) (server.Id, error) {
		return clientId, nil
	}
	exchangeLogf = func(format string, args ...any) {
		self.logStateLock.Lock()
		defer self.logStateLock.Unlock()
		self.logged = append(self.logged, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() {
		exchangeValidateClient = previousValidate
		exchangeProofKey = previousProofKey
		exchangeClientSidecarId = previousSidecarId
		exchangeClientSubject = previousSubject
		exchangeLogf = previousLogf
	})
	return self
}

// Makes the fixture's network one whose log api holds, as a paid plan's is. One with no plan keeps its log itself from
// the start (§7.8's Community rows; the community method). Called inside the test's database.
func (self *exchangeFixture) hosted(t testing.TB) {
	t.Helper()
	hostExchangeNetworkLog(t, self.networkId)
}

// Our servers hold the network's log whatever its plan. A binary with no mark of that hosts every Pro network's log, so
// there the network has a Pro balance, and an entry 0 at api.
func hostExchangeNetworkLog(t testing.TB, networkId server.Id) {
	t.Helper()
	if server.SidecarMg2Linked() {
		if err := model.Testing_HoldNetworkLog(context.Background(), networkId); err != nil {
			t.Fatal(err)
		}
		return
	}
	now := server.NowUtc()
	model.AddTransferBalance(context.Background(), &model.TransferBalance{
		NetworkId:             networkId,
		StartTime:             now.Add(-time.Hour),
		EndTime:               now.Add(30 * 24 * time.Hour),
		StartBalanceByteCount: 1024,
		BalanceByteCount:      1024,
		Pro:                   true,
	})
	installTestHostedGenesis(t)
}

// A fresh proof of the exchange by key, over token.
func (self *exchangeFixture) proof(key ed25519.PrivateKey, token string) string {
	self.jti += 1
	return session.Testing_SignDpopProof(key, "POST", TokenEndpoint(), token, fmt.Sprintf("exchange-jti-%d-%s", self.jti, server.NewId()), server.NowUtc())
}

func (self *exchangeFixture) resource(audience string) string {
	return "https://" + audience + ".exchange.example"
}

// The exchange's args for audience with a fresh proof.
func (self *exchangeFixture) args(audience string, scope string) *ExchangeArgs {
	return &ExchangeArgs{
		SubjectToken:     self.token,
		SubjectTokenType: ExchangeSubjectTokenType,
		Resources:        []string{self.resource(audience)},
		Scope:            scope,
		Proofs:           []string{self.proof(self.privateKey, self.token)},
	}
}

func (self *exchangeFixture) logLines() []string {
	self.logStateLock.Lock()
	defer self.logStateLock.Unlock()
	return append([]string{}, self.logged...)
}

func requireExchangeRefused(t testing.TB, name string, err error, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: err = %v, want %v", name, err, want)
	}
}

// A sidecar's client token and the ClientKey's proof buy a 15-minute service
// token for the audience the resource names, with the client's and its
// sidecar's ids, the granted scopes, and one log line.
func TestExchangeIssuesAServiceToken(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newExchangeFixture(t)
		self.hosted(t)

		result, err := Exchange(t.Context(), self.args("gkm", ""))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.IssuedTokenType, ExchangeIssuedTokenType)
		connect.AssertEqual(t, result.TokenType, "Bearer")
		if result.ExpiresIn <= int64((ServiceTokenDuration-time.Minute).Seconds()) || int64(ServiceTokenDuration.Seconds()) < result.ExpiresIn {
			t.Fatalf("expires_in = %d", result.ExpiresIn)
		}
		connect.AssertEqual(t, result.Scope, "")

		claims, err := newTestServiceTokenVerifier(t).Verify(result.AccessToken, "gkm")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, claims.NetworkId, self.networkId)
		connect.AssertEqual(t, claims.ClientId, self.clientId)
		connect.AssertEqual(t, *claims.SidecarId, self.sidecarId)
		// its own subject is no claim
		connect.AssertEqual(t, claims.SubjectClientId == nil, true)
		connect.AssertEqual(t, claims.ProjVersion, uint64(0))
		connect.AssertEqual(t, len(claims.Scopes()), 0)
		// and the token is no service token for another audience
		_, err = newTestServiceTokenVerifier(t).Verify(result.AccessToken, "evs")
		connect.AssertEqual(t, err != nil, true)
	})
}

// sockets is a service audience (QD-1029): the exchange issues a sockets token
// naming the client's sidecar, which verifies at sockets and at no other
// audience, and no evs token verifies at sockets.
func TestExchangeIssuesASocketsToken(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newExchangeFixture(t)
		self.hosted(t)

		result, err := Exchange(t.Context(), self.args("sockets", ""))
		connect.AssertEqual(t, err, nil)
		claims, err := newTestServiceTokenVerifier(t).Verify(result.AccessToken, "sockets")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, claims.NetworkId, self.networkId)
		connect.AssertEqual(t, claims.ClientId, self.clientId)
		connect.AssertEqual(t, *claims.SidecarId, self.sidecarId)
		connect.AssertEqual(t, len(claims.Scopes()), 0)
		_, err = newTestServiceTokenVerifier(t).Verify(result.AccessToken, "evs")
		connect.AssertEqual(t, errors.Is(err, ErrInvalidServiceToken), true)

		evsResult, err := Exchange(t.Context(), self.args("evs", ""))
		connect.AssertEqual(t, err, nil)
		_, err = newTestServiceTokenVerifier(t).Verify(evsResult.AccessToken, "sockets")
		connect.AssertEqual(t, errors.Is(err, ErrInvalidServiceToken), true)
	})
}

// §22.5's §7 row: a copied client token buys nothing, a proof by another key is
// refused, and a replayed proof is refused, each as invalid_dpop_proof.
func TestExchangeRefusesACopiedTokenAndAReplayedProof(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newExchangeFixture(t)
		self.hosted(t)

		copied := self.args("evs", "")
		copied.Proofs = nil
		_, err := Exchange(t.Context(), copied)
		requireExchangeRefused(t, "a copy alone", err, ErrInvalidDpopProof)

		twice := self.args("evs", "")
		twice.Proofs = append(twice.Proofs, twice.Proofs[0])
		_, err = Exchange(t.Context(), twice)
		requireExchangeRefused(t, "two proofs", err, ErrInvalidDpopProof)

		_, otherKey, err := ed25519.GenerateKey(rand.Reader)
		connect.AssertEqual(t, err, nil)
		other := self.args("evs", "")
		other.Proofs = []string{self.proof(otherKey, self.token)}
		_, err = Exchange(t.Context(), other)
		requireExchangeRefused(t, "another key", err, ErrInvalidDpopProof)

		// a proof over another token, as a proof made for the bearer of
		// another request would be
		wrongToken := self.args("evs", "")
		wrongToken.Proofs = []string{self.proof(self.privateKey, "another.client.token")}
		_, err = Exchange(t.Context(), wrongToken)
		requireExchangeRefused(t, "another token's proof", err, ErrInvalidDpopProof)

		// a proof for api's routes, not the issuer's token endpoint
		apiProof := self.args("evs", "")
		apiProof.Proofs = []string{session.Testing_SignDpopProof(self.privateKey, "POST", "https://api.exchange.example/oauth/token", self.token, "api-jti-"+server.NewId().String(), server.NowUtc())}
		_, err = Exchange(t.Context(), apiProof)
		requireExchangeRefused(t, "an api proof", err, ErrInvalidDpopProof)

		replayed := self.args("evs", "")
		_, err = Exchange(t.Context(), replayed)
		connect.AssertEqual(t, err, nil)
		_, err = Exchange(t.Context(), replayed)
		requireExchangeRefused(t, "a replayed proof", err, ErrInvalidDpopProof)
	})
}

// A refused proof's log line names the client and the check that failed, which
// tells a device on another key from one with a clock ahead. The caller is told
// neither.
func TestExchangeLogsWhichCheckOfAProofFailed(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newExchangeFixture(t)
		_, otherKey, err := ed25519.GenerateKey(rand.Reader)
		connect.AssertEqual(t, err, nil)
		dated := func(offset time.Duration) string {
			return session.Testing_SignDpopProof(self.privateKey, "POST", TokenEndpoint(), self.token, "dated-jti-"+server.NewId().String(), server.NowUtc().Add(offset))
		}
		for _, c := range []struct {
			proof string
			check string
		}{
			{proof: self.proof(otherKey, self.token), check: "jwk is not the bound key"},
			{proof: self.proof(self.privateKey, "another.client.token"), check: "ath is not the token's hash"},
			{proof: dated(10 * time.Minute), check: "ahead of this clock"},
			{proof: dated(-10 * time.Minute), check: "behind this clock"},
			{proof: "not\na proof", check: "malformed"},
		} {
			args := self.args("evs", "")
			args.Proofs = []string{c.proof}
			_, err := Exchange(t.Context(), args)
			requireExchangeRefused(t, c.check, err, ErrInvalidDpopProof)
			answer := httptest.NewRecorder()
			writeExchangeError(answer, err)
			lines := self.logLines()
			line := strings.TrimSuffix(lines[len(lines)-1], "\n")
			if !strings.Contains(line, c.check) || !strings.Contains(line, self.clientId.String()) || strings.Contains(line, "\n") {
				t.Errorf("the log says %q, not %q of client %s", line, c.check, self.clientId)
			}
			if body := answer.Body.String(); answer.Code != http.StatusBadRequest || strings.Contains(body, c.check) || strings.Contains(body, self.clientId.String()) {
				t.Errorf("the caller is told %d %s", answer.Code, body)
			}
		}
	})
}

// A subject token past its exp is refused with reject_expired off, the state
// before the fleet flips it, a sidecar's and an ordinary client's alike.
func TestExchangeRefusesAnExpiredSubjectToken(t *testing.T) {
	self := newExchangeFixture(t)
	defer session.Testing_SetRejectExpired(false)()

	network := session.NewByJwt(self.networkId, server.NewId(), "exchange-test", false, false)
	for _, strictExp := range []bool{true, false} {
		client := network.Client(server.NewId(), self.clientId)
		client.SetStrictExp(strictExp)
		client.ExpiresAt = gojwt.NewNumericDate(server.NowUtc().Add(-time.Minute))
		args := self.args("evs", "")
		args.SubjectToken = client.Testing_Sign()
		args.Proofs = []string{self.proof(self.privateKey, args.SubjectToken)}
		_, err := Exchange(t.Context(), args)
		requireExchangeRefused(t, fmt.Sprintf("strict_exp %t", strictExp), err, ErrInvalidGrant)
	}

	// and a network token, which names no client, is no subject
	args := self.args("evs", "")
	args.SubjectToken = network.Testing_Sign()
	_, err := Exchange(t.Context(), args)
	requireExchangeRefused(t, "a network token", err, ErrInvalidGrant)

	args = self.args("evs", "")
	args.SubjectToken = "not a token"
	_, err = Exchange(t.Context(), args)
	requireExchangeRefused(t, "not a token", err, ErrInvalidGrant)

	args = self.args("evs", "")
	args.SubjectTokenType = "urn:ietf:params:oauth:token-type:access_token"
	_, err = Exchange(t.Context(), args)
	requireExchangeRefused(t, "another subject type", err, ErrInvalidRequest)
}

// An inactive or reaped client, or one whose subject cannot be told, is
// refused, and a store that cannot answer is the server's error, not a refusal
// of the client.
func TestExchangeRefusesAnInactiveClient(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newExchangeFixture(t)

		exchangeValidateClient = func(ctx context.Context, byJwt *session.ByJwt) error {
			return errors.New("client is not active")
		}
		_, err := Exchange(t.Context(), self.args("evs", ""))
		requireExchangeRefused(t, "inactive", err, ErrInvalidGrant)

		exchangeValidateClient = func(ctx context.Context, byJwt *session.ByJwt) error {
			return errors.Join(session.ErrAuthUnavailable, errors.New("store down"))
		}
		_, err = Exchange(t.Context(), self.args("evs", ""))
		if err == nil || errors.Is(err, ErrInvalidGrant) {
			t.Fatalf("an unavailable store: err = %v", err)
		}

		// nor is a key that could not be read a proof that does not hold
		proofKey := exchangeProofKey
		exchangeProofKey = func(ctx context.Context, clientId server.Id) (ed25519.PublicKey, error) {
			return nil, fmt.Errorf("%w: store down", model.ErrClientKeyUnread)
		}
		_, err = Exchange(t.Context(), self.args("evs", ""))
		requireExchangeRefused(t, "an unread key", err, ErrExchangeUnavailable)
		if errors.Is(err, ErrInvalidDpopProof) {
			t.Fatalf("an unread key: err = %v", err)
		}
		exchangeProofKey = proofKey

		exchangeValidateClient = func(ctx context.Context, byJwt *session.ByJwt) error { return nil }
		exchangeClientSubject = func(ctx context.Context, networkId server.Id, clientId server.Id) (server.Id, error) {
			return server.Id{}, errors.New("unresolved")
		}
		_, err = Exchange(t.Context(), self.args("evs", ""))
		requireExchangeRefused(t, "no subject", err, ErrInvalidGrant)
	})
}

// The exchange never issues the api audience, nor one the resource does not name
// exactly.
func TestExchangeNeverIssuesTheApiAudience(t *testing.T) {
	self := newExchangeFixture(t)
	for name, resources := range map[string][]string{
		"the api":          {"https://api.exchange.example"},
		"the api's path":   {"https://api.exchange.example/"},
		"the issuer":       {testIssuer},
		"another domain":   {"https://evs.other.example"},
		"http":             {"http://evs.exchange.example"},
		"a path":           {"https://evs.exchange.example/evs/v1"},
		"a query":          {"https://evs.exchange.example?x=1"},
		"a fragment":       {"https://evs.exchange.example#x"},
		"credentials":      {"https://user@evs.exchange.example"},
		"no such service":  {"https://web.exchange.example"},
		"two resources":    {self.resource("evs"), self.resource("gkm")},
		"none":             nil,
		"a bare audience":  {"evs"},
		"a deeper subhost": {"https://x.evs.exchange.example"},
	} {
		args := self.args("evs", "")
		args.Resources = resources
		_, err := Exchange(t.Context(), args)
		requireExchangeRefused(t, name, err, ErrInvalidTarget)
	}
	for _, audience := range []string{"evs", "gkm", "dns", "certs", "mail", "sockets"} {
		got, err := serviceAudienceForResource(self.resource(audience))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, got, audience)
		got, err = serviceAudienceForResource(self.resource(audience) + "/")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, got, audience)
	}
}

// An issuer that cannot check admission refuses every exchange, including the
// empty-scope tokens used at sockets.
func TestExchangeGrantsNoScopeWithoutAProjection(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newExchangeFixture(t)
		self.hosted(t)
		defer SetExchangeScopeSource(nil)()
		repoId := server.NewId()
		memberId := server.NewId()
		for _, request := range []struct{ audience, scope string }{
			{audience: "sockets"},
			{audience: "evs", scope: "repo:" + repoId.String() + ":r"},
			{audience: "gkm", scope: "recovery:" + memberId.String()},
		} {
			_, err := Exchange(t.Context(), self.args(request.audience, request.scope))
			requireExchangeRefused(t, request.audience, err, ErrExchangeUnavailable)
		}
	})
}

func TestExchangeRefusesA65thRepoScope(t *testing.T) {
	self := newExchangeFixture(t)
	defer SetExchangeScopeSource(&grantEverythingSource{})()

	repoScopes := []string{}
	for i := 0; i <= ServiceTokenMaxRepoScopeCount; i += 1 {
		repoScopes = append(repoScopes, "repo:"+server.NewId().String()+":r")
	}
	_, err := Exchange(t.Context(), self.args("evs", strings.Join(repoScopes, " ")))
	requireExchangeRefused(t, "65 repo: scopes", err, ErrInvalidScope)

	_, err = Exchange(t.Context(), self.args("evs", "repo:\""))
	requireExchangeRefused(t, "not a scope", err, ErrInvalidScope)
}

// A scope is its id, whatever the spelling: two spellings are one scope, asked
// of the source once and in the one text the services compare.
func TestExchangeCountsAScopeInTwoSpellingsOnce(t *testing.T) {
	repoId, memberId := server.NewId().String(), server.NewId().String()
	plain := func(id string) string { return strings.ReplaceAll(id, "-", "") }
	scopes, err := exchangeScopes(strings.Join([]string{
		"repo:" + plain(repoId) + ":r", "repo:" + repoId + ":r", "repo:" + strings.ToUpper(repoId) + ":r",
		"repo:" + plain(repoId) + ":admin",
		"recovery:" + plain(memberId), "recovery:" + memberId,
		"repo:" + repoId[1:] + ":r", "feedback:send",
	}, " "))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, scopes, []string{
		"repo:" + repoId + ":r", "repo:" + repoId + ":admin", "recovery:" + memberId,
		"repo:" + repoId[1:] + ":r", "feedback:send",
	})

	// 64 repo: scopes stay 64 when each is asked in both spellings
	repoScopes := []string{}
	for range ServiceTokenMaxRepoScopeCount {
		id := server.NewId().String()
		repoScopes = append(repoScopes, "repo:"+id+":r", "repo:"+plain(id)+":r")
	}
	scopes, err = exchangeScopes(strings.Join(repoScopes, " "))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, len(scopes), ServiceTokenMaxRepoScopeCount)
}

// A projection's source grants what its rows give: at most what was asked, with
// its position, member and actor in the claims, 64 repo: scopes included.
type grantEverythingSource struct {
	projVersion uint64
	memberId    server.Id
	requests    []*ExchangeScopeRequest
}

func (self *grantEverythingSource) Grant(ctx context.Context, request *ExchangeScopeRequest) (*ExchangeScopeGrant, error) {
	self.requests = append(self.requests, request)
	return &ExchangeScopeGrant{
		Scopes:      request.Scopes,
		ProjVersion: self.projVersion,
		MemberId:    &self.memberId,
		Act:         &ServiceTokenActor{Subject: "actor"},
	}, nil
}

// A source that grants a scope nobody asked for is the server's error.
type grantExtraSource struct{}

func (self grantExtraSource) Grant(ctx context.Context, request *ExchangeScopeRequest) (*ExchangeScopeGrant, error) {
	return &ExchangeScopeGrant{Scopes: append(request.Scopes, "repo:extra:admin")}, nil
}

func TestExchangeTakesItsScopesFromTheInstalledSource(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newExchangeFixture(t)
		self.hosted(t)
		source := &grantEverythingSource{projVersion: 4242, memberId: server.NewId()}
		defer SetExchangeScopeSource(source)()

		repoScopes := []string{}
		for i := 0; i < ServiceTokenMaxRepoScopeCount; i += 1 {
			repoScopes = append(repoScopes, "repo:"+server.NewId().String()+":r")
		}
		// a repeat is asked once
		scope := strings.Join(repoScopes, " ") + " " + repoScopes[0]
		result, err := Exchange(t.Context(), self.args("evs", scope))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(source.requests), 1)
		request := source.requests[0]
		connect.AssertEqual(t, request.NetworkId, self.networkId)
		connect.AssertEqual(t, request.ClientId, self.clientId)
		connect.AssertEqual(t, request.SubjectClientId, self.clientId)
		connect.AssertEqual(t, *request.SidecarId, self.sidecarId)
		connect.AssertEqual(t, request.Audience, "evs")
		connect.AssertEqual(t, request.Scopes, repoScopes)

		claims, err := newTestServiceTokenVerifier(t).Verify(result.AccessToken, "evs")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, claims.Scopes(), repoScopes)
		connect.AssertEqual(t, claims.ProjVersion, uint64(4242))
		connect.AssertEqual(t, *claims.MemberId, source.memberId)
		connect.AssertEqual(t, claims.Act.Subject, "actor")
		connect.AssertEqual(t, result.Scope, strings.Join(repoScopes, " "))

		defer SetExchangeScopeSource(grantExtraSource{})()
		_, err = Exchange(t.Context(), self.args("evs", repoScopes[0]))
		if err == nil || errors.Is(err, ErrInvalidScope) {
			t.Fatalf("an over-granting source: err = %v", err)
		}
	})
}

// While a restore runs, the exchange holds every request (§19.10).
func TestExchangeRefusesWhileAReseedRuns(t *testing.T) {
	server.DefaultTestEnv().Start(t)
	self := newExchangeFixture(t)
	self.hosted(t)
	defer server.Testing_PushSidecarConfig("sidecar:\n  reseed: true\n")()
	_, err := Exchange(t.Context(), self.args("evs", ""))
	requireExchangeRefused(t, "reseed", err, ErrRestoreRequired)
}

// No token or proof reaches api's service log: the exchange's own line carries
// §2.8 api-11's ids and the DPoP key's thumbprint, and refusals carry their
// reason.
func TestExchangeLogsNoToken(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newExchangeFixture(t)
		self.hosted(t)

		args := self.args("evs", "")
		result, err := Exchange(t.Context(), args)
		connect.AssertEqual(t, err, nil)
		refused := self.args("evs", "")
		refused.Proofs = []string{self.proof(self.privateKey, "another.client.token")}
		w := httptest.NewRecorder()
		writeExchangeError(w, func() error { _, err := Exchange(t.Context(), refused); return err }())
		connect.AssertEqual(t, w.Code, http.StatusBadRequest)

		lines := self.logLines()
		if len(lines) != 2 {
			t.Fatalf("logged %q", lines)
		}
		joined := strings.Join(lines, "\n")
		for name, secret := range map[string]string{
			"the subject token": self.token,
			"the access token":  result.AccessToken,
			"a proof":           args.Proofs[0],
			"a refused proof":   refused.Proofs[0],
		} {
			for _, part := range strings.Split(secret, ".") {
				if 16 <= len(part) && strings.Contains(joined, part) {
					t.Fatalf("the log holds %s", name)
				}
			}
		}
		if !strings.Contains(lines[0], self.clientId.String()) || !strings.Contains(lines[0], self.sidecarId.String()) || !strings.Contains(lines[0], "aud evs") || !strings.Contains(lines[0], "dpop_jkt ") {
			t.Fatalf("the exchange's line = %q", lines[0])
		}
	})
}

// The token route reads the grant type first: an exchange names no client_id,
// and is answered by the exchange, not refused as invalid_client.
func TestTokenHandlerRoutesTheExchange(t *testing.T) {
	self := newExchangeFixture(t)
	form := url.Values{
		"grant_type":         {ExchangeGrantType},
		"subject_token":      {self.token},
		"subject_token_type": {ExchangeSubjectTokenType},
		"resource":           {"https://api.exchange.example"},
	}
	r := httptest.NewRequest("POST", "/oauth/token", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	TokenHandler(w, r)
	connect.AssertEqual(t, w.Code, http.StatusBadRequest)
	answer := map[string]string{}
	connect.AssertEqual(t, json.Unmarshal(w.Body.Bytes(), &answer), nil)
	connect.AssertEqual(t, answer["error"], "invalid_target")
	connect.AssertEqual(t, strings.Contains(w.Body.String(), self.token), false)

	// and the discovery document says so
	metadata := ServerMetadata()
	found := false
	for _, grantType := range metadata.GrantTypesSupported {
		found = found || grantType == ExchangeGrantType
	}
	connect.AssertEqual(t, found, true)
}

// §7.8's Community rows (D-TEAM-38, storage-community-api): the network's log
// is in a local store, as answer says, until the test ends; the client is no
// forwarding client unless forwardOnly says so.
func (self *exchangeFixture) community(t testing.TB, answer func() (local bool, inGrace bool, err error), forwardOnly bool) {
	t.Helper()
	previousLocal := exchangeNetworkLogLocal
	previousForwardOnly := exchangeScopeClientForwardOnly
	exchangeNetworkLogLocal = func(ctx context.Context, networkId server.Id) (bool, bool, error) {
		if networkId != self.networkId {
			return false, false, errors.New("another network")
		}
		return answer()
	}
	exchangeScopeClientForwardOnly = func(ctx context.Context, networkId server.Id, clientId server.Id) (bool, error) {
		return forwardOnly, nil
	}
	t.Cleanup(func() {
		exchangeNetworkLogLocal = previousLocal
		exchangeScopeClientForwardOnly = previousForwardOnly
	})
}

// A source that counts what it is asked and grants nothing: on Community the
// exchange asks it nothing outside evs and gkm in a grace.
type countingSource struct {
	lock     sync.Mutex
	requests []*ExchangeScopeRequest
}

func (self *countingSource) Grant(ctx context.Context, request *ExchangeScopeRequest) (*ExchangeScopeGrant, error) {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.requests = append(self.requests, request)
	return nil, fmt.Errorf("%w: the counting source grants nothing", ErrInvalidGrant)
}

func (self *countingSource) count() int {
	self.lock.Lock()
	defer self.lock.Unlock()
	return len(self.requests)
}

// A Community network's exchange checks no admission and reads no projection:
// sockets, dns, certs, mail and compute each issue to an active sidecar client
// with proj_v 0, no scope and no member, naming the client's sidecar, and the
// installed source is never asked.
func TestExchangeCommunityIssuesWithNoAdmission(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newExchangeFixture(t)
		source := &countingSource{}
		defer SetExchangeScopeSource(source)()
		self.community(t, func() (bool, bool, error) { return true, false, nil }, false)

		for _, audience := range []string{"sockets", "dns", "certs", "mail", "compute"} {
			result, err := Exchange(t.Context(), self.args(audience, ""))
			if err != nil {
				t.Fatalf("%s: %v", audience, err)
			}
			claims, err := newTestServiceTokenVerifier(t).Verify(result.AccessToken, audience)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, claims.NetworkId, self.networkId)
			connect.AssertEqual(t, claims.ClientId, self.clientId)
			connect.AssertEqual(t, *claims.SidecarId, self.sidecarId)
			connect.AssertEqual(t, claims.ProjVersion, uint64(0))
			connect.AssertEqual(t, claims.MemberId == nil, true)
			connect.AssertEqual(t, claims.Act == nil, true)
			connect.AssertEqual(t, len(claims.Scopes()), 0)
			connect.AssertEqual(t, result.Scope, "")
		}
		connect.AssertEqual(t, source.count(), 0)
		// each line says proj_v 0 and no member
		for _, line := range self.logLines() {
			if !strings.Contains(line, "proj_v 0") || !strings.Contains(line, "member none") {
				t.Fatalf("the exchange's line = %q", line)
			}
		}
	})
}

// Outside a downgrade's grace a Community network's evs and gkm are its local
// stores': both audiences are refused invalid_target, whatever is asked, and
// so is api's own, never issued. A scope at a Community audience is refused
// invalid_scope, a forwarding client too, and a client bound to no sidecar
// invalid_grant. None asks the source.
func TestExchangeCommunityRefusesEvsAndGkmOutsideAGrace(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newExchangeFixture(t)
		source := &countingSource{}
		defer SetExchangeScopeSource(source)()
		self.community(t, func() (bool, bool, error) { return true, false, nil }, false)

		repoScope := "repo:" + server.NewId().String() + ":r"
		recoveryScope := "recovery:" + self.userId.String()
		for _, request := range []struct{ audience, scope string }{
			{audience: "evs"},
			{audience: "evs", scope: repoScope},
			{audience: "gkm"},
			{audience: "gkm", scope: recoveryScope},
			{audience: "api"},
		} {
			_, err := Exchange(t.Context(), self.args(request.audience, request.scope))
			requireExchangeRefused(t, request.audience+" "+request.scope, err, ErrInvalidTarget)
		}
		for _, scope := range []string{repoScope, recoveryScope, "forward_only"} {
			_, err := Exchange(t.Context(), self.args("sockets", scope))
			requireExchangeRefused(t, "sockets "+scope, err, ErrInvalidScope)
		}

		previousSidecarId := exchangeClientSidecarId
		exchangeClientSidecarId = func(ctx context.Context, networkId server.Id, clientId server.Id) *server.Id {
			return nil
		}
		_, err := Exchange(t.Context(), self.args("sockets", ""))
		requireExchangeRefused(t, "an unbound client", err, ErrInvalidGrant)
		exchangeClientSidecarId = previousSidecarId

		self.community(t, func() (bool, bool, error) { return true, false, nil }, true)
		_, err = Exchange(t.Context(), self.args("sockets", ""))
		requireExchangeRefused(t, "a forwarding client", err, ErrInvalidScope)

		connect.AssertEqual(t, source.count(), 0)
	})
}

// In a downgrade's grace, a lapse's included, evs and gkm come from the source,
// api's last state, with its position, while sockets and the rest keep the
// Community rule and never reach it.
func TestExchangeCommunityGraceTakesEvsAndGkmFromApisLastState(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newExchangeFixture(t)
		source := &grantEverythingSource{projVersion: 77, memberId: server.NewId()}
		defer SetExchangeScopeSource(source)()
		self.community(t, func() (bool, bool, error) { return true, true, nil }, false)

		repoScope := "repo:" + server.NewId().String() + ":r"
		for _, audience := range []string{"evs", "gkm"} {
			result, err := Exchange(t.Context(), self.args(audience, repoScope))
			connect.AssertEqual(t, err, nil)
			claims, err := newTestServiceTokenVerifier(t).Verify(result.AccessToken, audience)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, claims.ProjVersion, uint64(77))
			connect.AssertEqual(t, claims.Scopes(), []string{repoScope})
		}
		connect.AssertEqual(t, len(source.requests), 2)

		result, err := Exchange(t.Context(), self.args("sockets", ""))
		connect.AssertEqual(t, err, nil)
		claims, err := newTestServiceTokenVerifier(t).Verify(result.AccessToken, "sockets")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, claims.ProjVersion, uint64(0))
		connect.AssertEqual(t, claims.MemberId == nil, true)
		connect.AssertEqual(t, len(source.requests), 2)
	})
}

// A network whose log is api's takes the source alone, as before the rule; a
// read of the rule that fails refuses temporarily_unavailable, granting
// nothing.
func TestExchangeCommunityRuleOffOrUnreadable(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newExchangeFixture(t)
		self.hosted(t)
		source := &grantEverythingSource{projVersion: 9, memberId: server.NewId()}
		defer SetExchangeScopeSource(source)()

		// the rule itself, over the network's rows: its log is held here
		result, err := Exchange(t.Context(), self.args("sockets", ""))
		connect.AssertEqual(t, err, nil)
		claims, err := newTestServiceTokenVerifier(t).Verify(result.AccessToken, "sockets")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, claims.ProjVersion, uint64(9))
		connect.AssertEqual(t, len(source.requests), 1)

		self.community(t, func() (bool, bool, error) { return false, false, nil }, false)
		_, err = Exchange(t.Context(), self.args("evs", ""))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(source.requests), 2)

		self.community(t, func() (bool, bool, error) { return false, false, errors.New("tier unreadable") }, false)
		for _, audience := range []string{"sockets", "evs"} {
			_, err = Exchange(t.Context(), self.args(audience, ""))
			requireExchangeRefused(t, audience, err, ErrExchangeUnavailable)
		}
		connect.AssertEqual(t, len(source.requests), 2)
	})
}

// Re-seed mode never holds what a Community network's exchange issues, since
// no log of its here could end the mode, and never opens its evs or gkm
// outside a grace. In a grace it holds the hosted copies as every other's.
func TestExchangeCommunityUnderReseed(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newExchangeFixture(t)
		defer server.Testing_PushSidecarConfig("sidecar:\n  reseed: true\n")()
		previousResumed := exchangeReseedResumed
		exchangeReseedResumed = func(ctx context.Context, networkId server.Id) (bool, error) { return false, nil }
		defer func() { exchangeReseedResumed = previousResumed }()
		inGrace := false
		self.community(t, func() (bool, bool, error) { return true, inGrace, nil }, false)

		_, err := Exchange(t.Context(), self.args("evs", "repo:"+server.NewId().String()+":admin"))
		requireExchangeRefused(t, "evs", err, ErrInvalidTarget)
		if _, err := Exchange(t.Context(), self.args("sockets", "")); err != nil {
			t.Errorf("a Community network's sockets token during another's re-seed: %v", err)
		}
		inGrace = true
		_, err = Exchange(t.Context(), self.args("evs", "repo:"+server.NewId().String()+":r"))
		requireExchangeRefused(t, "evs in a grace", err, ErrRestoreRequired)
		if _, err := Exchange(t.Context(), self.args("sockets", "")); err != nil {
			t.Errorf("a sockets token in a grace: %v", err)
		}
	})
}
