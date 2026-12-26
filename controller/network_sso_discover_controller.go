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
// availability checks run before the domain is read, so their refusals say
// nothing of it either.
//
// The request names the app that asks, its state and its code challenge, which
// are read before the domain is. No credential is read: who the identity links
// to is decided at the redeem (network_sso_sign_in_controller.go). While the
// process has no flow store every call answers 503, as BeginNetworkSso would for
// a routed one. The address is never logged.

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Tunables of discovery's limit.
type NetworkSsoDiscoverSettings struct {
	// One caller address's discoveries in AddressLookback: 30 in 10 min, an
	// office signing in behind one address. Each routed discovery fetches the
	// IdP's discovery document, so the limit also bounds what api asks of an
	// IdP for one caller. Non-positive limits nothing.
	AddressLimit    int
	AddressLookback time.Duration
	// The same over a longer time: 200 in 24 h, so that nobody tries out
	// domains by the thousand. Non-positive limits nothing.
	AddressLongLimit    int
	AddressLongLookback time.Duration
}

func DefaultNetworkSsoDiscoverSettings() *NetworkSsoDiscoverSettings {
	return &NetworkSsoDiscoverSettings{
		AddressLimit:    30,
		AddressLookback: 10 * time.Minute,

		AddressLongLimit:    200,
		AddressLongLookback: 24 * time.Hour,
	}
}

// The prefix of discovery's IP rate-limit histories.
const (
	networkSsoDiscoverRateLimitKeyPrefix     = "sso_discover."
	networkSsoDiscoverLongRateLimitKeyPrefix = "sso_discover_long."
)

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
// either limit. A caller whose address cannot be read is not limited here.
func limitNetworkSsoDiscover(clientSession *session.ClientSession, settings *NetworkSsoDiscoverSettings) error {
	rateLimitClient, err := server.NewRateLimitClient(clientSession.ClientAddress)
	if err != nil {
		clientAddressHash, _, err := clientSession.ClientAddressHashPort()
		if err != nil {
			return nil
		}
		rateLimitClient = server.NewStoredRateLimitClient(clientAddressHash)
	}
	for _, limit := range []struct {
		keyPrefix string
		count     int
		lookback  time.Duration
	}{
		{networkSsoDiscoverRateLimitKeyPrefix, settings.AddressLimit, settings.AddressLookback},
		{networkSsoDiscoverLongRateLimitKeyPrefix, settings.AddressLongLimit, settings.AddressLongLookback},
	} {
		if limit.count <= 0 {
			continue
		}
		_, allowed, err := server.CheckIpRateLimitAttempt(
			clientSession.Ctx,
			rateLimitClient,
			"",
			server.NowUtc(),
			server.IpRateLimitAttemptSettings{
				KeyPrefix:       limit.keyPrefix,
				AddressLookback: limit.lookback,
				// the history holds this attempt and refuses at its limit
				AddressLimit:   limit.count + 1,
				GlobalLookback: limit.lookback,
				GlobalLimit:    limit.count + 1,
			},
		)
		if err != nil {
			return fmt.Errorf("sso discover rate limit: %w", err)
		}
		if !allowed {
			return fmt.Errorf("%d Too many sign-in attempts. Try again later.", http.StatusTooManyRequests)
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
	if err := limitNetworkSsoDiscover(clientSession, settings); err != nil {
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
