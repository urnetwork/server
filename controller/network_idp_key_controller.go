package controller

// A team's own keys at its IdP (model/network_idp_key_model.go): the assertion
// api authenticates with at a private_key_jwt IdP's token endpoint, and the
// address where that IdP reads the team's public keys.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// RFC 7523 §2.2's name of a signed assertion.
const networkIdpClientAssertionType = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"

// Tunables of the keys' address and of the assertions.
type NetworkIdpKeyControllerSettings struct {
	// How long an assertion is good for. The IdP takes each once, and at once:
	// this is for its clock.
	AssertionTtl time.Duration
	// The random bytes of an assertion's jti.
	AssertionIdByteCount int
	// How long a reader may keep the keys. It is far below the day that people
	// are asked to leave between making a key and using it, and that a past key
	// stays (model.NetworkIdpKeySettings.PastDuration).
	MaxAge time.Duration
	// One caller address's reads in AddressLookback: 600 in 10 min, far more than
	// an IdP asks that serves many teams from one address and keeps nothing.
	// Non-positive limits nothing.
	AddressLimit    int
	AddressLookback time.Duration
}

func DefaultNetworkIdpKeyControllerSettings() *NetworkIdpKeyControllerSettings {
	return &NetworkIdpKeyControllerSettings{
		AssertionTtl:         5 * time.Minute,
		AssertionIdByteCount: 32,
		MaxAge:               time.Hour,
		AddressLimit:         600,
		AddressLookback:      10 * time.Minute,
	}
}

// The prefix of the address's IP rate-limit histories.
const networkIdpKeysRateLimitKeyPrefix = "sso_keys."

// The assertion that api is the IdP's client (RFC 7523 §3, OpenID Connect Core
// §9), for one request to its token endpoint at now: signed with the team's used
// key, good there alone, once, and for a few minutes. It is a credential, never
// logged.
func networkIdpClientAssertion(ctx context.Context, idp *model.NetworkIdp, tokenEndpoint string, now time.Time, settings *NetworkIdpKeyControllerSettings) (string, error) {
	key, err := model.GetNetworkIdpSigningKey(ctx, idp.NetworkId)
	if err != nil {
		return "", err
	}
	assertionId, err := networkSsoRandom(settings.AssertionIdByteCount)
	if err != nil {
		return "", err
	}
	// aud is one string, which every IdP reads
	return key.SignJwt(gojwt.MapClaims{
		"iss": idp.ClientId,
		"sub": idp.ClientId,
		"aud": tokenEndpoint,
		"jti": assertionId,
		"iat": now.Unix(),
		"exp": now.Add(settings.AssertionTtl).Unix(),
	})
}

// GET /auth/sso/keys/<network_id>: the public keys the team signs its assertions
// with, for its IdP, which carries no credential. An address without keys is
// answered as one of no network is.
func NetworkIdpKeys(w http.ResponseWriter, r *http.Request) {
	networkIdpKeysWithSettings(w, r, DefaultNetworkIdpKeyControllerSettings())
}

func networkIdpKeysWithSettings(w http.ResponseWriter, r *http.Request, settings *NetworkIdpKeyControllerSettings) {
	refuse := func(status int, message string) {
		// a team that makes its first key now is read at once
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, message, status)
	}
	clientSession, err := session.NewClientSessionFromRequest(r)
	if err != nil {
		refuse(http.StatusInternalServerError, "Please try again.")
		return
	}
	defer clientSession.Cancel()
	if allowed, err := allowNetworkIdpKeysRead(clientSession, settings); err != nil {
		glog.Infof("[sso]keys rate limit err = %s\n", err)
		refuse(http.StatusInternalServerError, "Please try again.")
		return
	} else if !allowed {
		refuse(http.StatusTooManyRequests, "Too many requests. Try again later.")
		return
	}
	var body []byte
	if pathValues := router.GetPathValues(r); len(pathValues) == 1 {
		if networkId, err := server.ParseId(pathValues[0]); err == nil {
			keySet, err := model.GetNetworkIdpPublicKeySet(clientSession.Ctx, networkId, server.NowUtc())
			if err == nil && keySet != nil {
				body, err = json.Marshal(keySet)
			}
			if err != nil {
				glog.Infof("[sso]keys err = %s\n", err)
				refuse(http.StatusInternalServerError, "Please try again.")
				return
			}
		}
	}
	if body == nil {
		refuse(http.StatusNotFound, "No keys.")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", int(settings.MaxAge/time.Second)))
	w.Write(body)
}

// Counts one read against the caller's address hash, before anything is looked
// up. A caller whose address cannot be read is not limited here, nor one the
// rate limits leave out.
func allowNetworkIdpKeysRead(clientSession *session.ClientSession, settings *NetworkIdpKeyControllerSettings) (bool, error) {
	if settings.AddressLimit <= 0 {
		return true, nil
	}
	rateLimitClient, err := server.NewRateLimitClient(clientSession.ClientAddress)
	if err != nil {
		clientAddressHash, _, err := clientSession.ClientAddressHashPort()
		if err != nil {
			return true, nil
		}
		rateLimitClient = server.NewStoredRateLimitClient(clientAddressHash)
	}
	_, allowed, err := server.CheckIpRateLimitAttempt(
		clientSession.Ctx,
		rateLimitClient,
		"",
		server.NowUtc(),
		server.IpRateLimitAttemptSettings{
			KeyPrefix:       networkIdpKeysRateLimitKeyPrefix,
			AddressLookback: settings.AddressLookback,
			// the history holds this attempt and refuses at its limit
			AddressLimit:   settings.AddressLimit + 1,
			GlobalLookback: settings.AddressLookback,
			GlobalLimit:    settings.AddressLimit + 1,
		},
	)
	if err != nil {
		return false, errors.New("the rate limit is unavailable")
	}
	return allowed, nil
}
