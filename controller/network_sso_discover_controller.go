package controller

// §7.6's SSO discovery (R-TEAM-4; TEAM-M6-06): POST /auth/sso-discover takes a
// sign-in address and, when its domain is one a team holds verified and the
// team has an IdP, begins a sign-in through that IdP (BeginNetworkSso) and
// answers the IdP's authorization request.
//
// Discovery must not say whether an unverified domain or an address exists.
// It reads only the address's domain and no user (model.NetworkSsoIdpOfEmail),
// and every address it does not route answers alike, an empty result: one
// that does not parse, a domain no network added, one added and not verified,
// one dropped, and a verified one whose team has no IdP. The limit and the
// availability checks run before the domain is looked up, so their refusals say
// nothing of it either.
//
// The request names the app that asks, its state and its code challenge, which
// are read before the domain is. No credential is read: who the identity links
// to is decided at the redeem (network_sso_sign_in_controller.go). While the
// process has no flow store every call answers 503, as BeginNetworkSso would for
// a routed one. The address is never logged.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Tunables of discovery's limits.
type NetworkSsoDiscoverSettings struct {
	// One caller address's discoveries in AddressLookback: 1000 in 10 min, so
	// that a whole office behind one address starts its day. Each routed
	// discovery fetches the IdP's discovery document, so the limit also bounds
	// what api asks of an IdP for one caller. Non-positive limits nothing.
	AddressLimit    int
	AddressLookback time.Duration
	// The different domains one caller address asks about in DomainLookback:
	// 200 in 24 h, so that nobody tries out domains by the thousand. A domain
	// it asked about already costs nothing more, so a team's people are one,
	// however many sign in behind the address. Non-positive limits nothing.
	DomainLimit    int
	DomainLookback time.Duration
}

func DefaultNetworkSsoDiscoverSettings() *NetworkSsoDiscoverSettings {
	return &NetworkSsoDiscoverSettings{
		AddressLimit:    1000,
		AddressLookback: 10 * time.Minute,

		DomainLimit:    200,
		DomainLookback: 24 * time.Hour,
	}
}

// The prefix of discovery's IP rate-limit histories.
const networkSsoDiscoverRateLimitKeyPrefix = "sso_discover."

// Adds a domain to the ones an address asked about, unless that is one too
// many: 1 for a domain it holds or takes, 0 for a refusal, which adds nothing.
// The scores are the times each was first asked, and one past the lookback goes.
// KEYS[1] the address's set. ARGV: now, the lookback (ms), the domain, the limit.
var networkSsoDiscoverDomainScript = server.NewRedisScript("sso_discover_domain", `
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', tonumber(ARGV[1]) - tonumber(ARGV[2]))
if redis.call('ZSCORE', KEYS[1], ARGV[3]) then
    return 1
end
if tonumber(ARGV[4]) <= redis.call('ZCARD', KEYS[1]) then
    return 0
end
redis.call('ZADD', KEYS[1], ARGV[1], ARGV[3])
redis.call('PEXPIRE', KEYS[1], ARGV[2])
return 1
`)

type NetworkSsoDiscoverArgs struct {
	// the address the person signs in with; only its domain is read
	Email string `json:"email"`
	// the app's state, whose platform names where the answer returns, and the
	// S256 challenge of the verifier the app redeems it with
	State         string `json:"state"`
	CodeChallenge string `json:"code_challenge"`
}

// Never the address.
func (self *NetworkSsoDiscoverArgs) String() string {
	return "NetworkSsoDiscoverArgs{}"
}

// As String, for %#v.
func (self *NetworkSsoDiscoverArgs) GoString() string {
	return self.String()
}

type NetworkSsoDiscoverResult struct {
	// the IdP's authorization request to send the browser to; absent when
	// the address's domain routes to no IdP
	AuthorizationUrl string `json:"authorization_url,omitempty"`
	// provider_unavailable, where the team's IdP does not answer
	Error *NetworkSsoError `json:"error,omitempty"`
}

// Counts one discovery against the caller's address hash and refuses past
// either limit, whatever the domain routes to: a refusal comes before the
// domain is looked up. A caller whose address cannot be read is not limited
// here, nor one the rate limits leave out.
func limitNetworkSsoDiscover(clientSession *session.ClientSession, email string, settings *NetworkSsoDiscoverSettings) error {
	ctx := clientSession.Ctx
	rateLimitClient, err := server.NewRateLimitClient(clientSession.ClientAddress)
	if err != nil {
		clientAddressHash, _, err := clientSession.ClientAddressHashPort()
		if err != nil {
			return nil
		}
		rateLimitClient = server.NewStoredRateLimitClient(clientAddressHash)
	}
	refused := fmt.Errorf("%d Too many sign-in attempts. Try again later.", http.StatusTooManyRequests)
	now := server.NowUtc()
	if 0 < settings.AddressLimit {
		_, allowed, err := server.CheckIpRateLimitAttempt(
			ctx,
			rateLimitClient,
			"",
			now,
			server.IpRateLimitAttemptSettings{
				KeyPrefix:       networkSsoDiscoverRateLimitKeyPrefix,
				AddressLookback: settings.AddressLookback,
				// the history holds this attempt and refuses at its limit
				AddressLimit:   settings.AddressLimit + 1,
				GlobalLookback: settings.AddressLookback,
				GlobalLimit:    settings.AddressLimit + 1,
			},
		)
		if err != nil {
			return fmt.Errorf("sso discover rate limit: %w", err)
		}
		if !allowed {
			return refused
		}
	}
	if 0 < settings.DomainLimit && !rateLimitClient.Excluded() {
		// neither the address nor its domain is kept in clear
		addressHash := rateLimitClient.IpHashHex()
		domainHash := sha256.Sum256([]byte(addressHash + "/" + model.NetworkSsoDomainOfEmail(email)))
		var allowed int64
		var err error
		server.Redis(ctx, func(r server.RedisClient) {
			allowed, err = networkSsoDiscoverDomainScript.Run(
				ctx,
				r,
				[]string{fmt.Sprintf("{sso_discover_domains_%s}", addressHash)},
				now.UnixMilli(),
				settings.DomainLookback.Milliseconds(),
				hex.EncodeToString(domainHash[:16]),
				settings.DomainLimit,
			).Int64()
		})
		if err != nil {
			return fmt.Errorf("sso discover domain limit: %w", err)
		}
		if allowed != 1 {
			return refused
		}
	}
	return nil
}

// POST /auth/sso-discover (§7.6).
func NetworkSsoDiscover(discover *NetworkSsoDiscoverArgs, clientSession *session.ClientSession) (*NetworkSsoDiscoverResult, error) {
	return networkSsoDiscoverWithSettings(discover, clientSession, DefaultNetworkSsoDiscoverSettings())
}

func networkSsoDiscoverWithSettings(discover *NetworkSsoDiscoverArgs, clientSession *session.ClientSession, settings *NetworkSsoDiscoverSettings) (*NetworkSsoDiscoverResult, error) {
	// before the domain is read, so neither refusal depends on it
	if model.CurrentNetworkSsoFlowStore() == nil {
		return nil, fmt.Errorf("%d Sign-in through an IdP is not available yet.", http.StatusServiceUnavailable)
	}
	if err := limitNetworkSsoDiscover(clientSession, discover.Email, settings); err != nil {
		return nil, err
	}
	app := &NetworkSsoApp{State: discover.State, Challenge: discover.CodeChallenge}
	if !app.valid() {
		return nil, fmt.Errorf("%d A sign-in names its app's state and code challenge.", http.StatusBadRequest)
	}
	idpId := model.NetworkSsoIdpOfEmail(clientSession.Ctx, discover.Email)
	if idpId == nil {
		return &NetworkSsoDiscoverResult{}, nil
	}
	begin, err := BeginNetworkSso(clientSession.Ctx, *idpId, app, discover.Email)
	if errors.Is(err, errNetworkSsoProviderUnavailable) {
		return &NetworkSsoDiscoverResult{Error: &NetworkSsoError{Code: NetworkSsoErrorProviderUnavailable, Message: err.Error()}}, nil
	}
	if err != nil {
		return nil, err
	}
	return &NetworkSsoDiscoverResult{AuthorizationUrl: begin.AuthorizationUrl}, nil
}
