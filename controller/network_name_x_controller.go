package controller

// The sign-in at X that a claim on a network name rests on (sidecar DESIGN-NAMES.md section 2). It is not the sign-in to
// URnetwork (auth_x_oauth_controller.go): it signs in nobody, asks X for no address, and proves one thing, that the
// person who has this app open has the X account now.
//
//	POST /network/name/x-start    the app's attempt, for its network and its person: X's page to open
//	GET  /auth/x/callback         X brings the browser back; this server reads the account at X
//	POST /network/name/x-finish   the same app ends the attempt with its secret and the browser's code
//
// Everything about an attempt is here, in Redis, for ten minutes, and each step takes it once. So a link to X's page
// that somebody else opens, and signs in at, brings its code to their browser, never to the app that began: the app's
// secret alone, or the browser's code alone, ends nothing, and neither does another network's or another person's
// sign-in. What stays of the attempt is a proof (model.NetworkNameXProof), good for ten minutes and one claim.
//
// X's access token is used for one read and given back. A waiting claim is read again by the account's id with the app's
// own token (networkNameXRead), with nobody signed in.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The states of these attempts begin so, which no other sign-in's does: xOAuthSplitProviderState needs a "~".
const networkNameXStatePrefix = "network-name."

const networkNameXScope = "tweet.read users.read"

const (
	networkNameXFlowTtl  = 10 * time.Minute
	networkNameXProofTtl = 10 * time.Minute
	// one network's attempts in an hour: each is a paid read at X
	networkNameXFlowsPerHour = 20
	networkNameXReadTimeout  = 10 * time.Second
)

const networkNameXTerminalPlatform = "terminal"

// The version of what the app says before the person goes to X (sdk SidecarNameXDisclosureVersion).
const networkNameXDisclosureVersion = 1

// X's endpoints; tests point them at a stand-in.
var (
	networkNameXUserUrl   = "https://api.x.com/2/users/me?user.fields=created_at,parody,username"
	networkNameXRevokeUrl = "https://api.x.com/2/oauth2/revoke"
	// with the account's id and the fields after it
	networkNameXLookupUrl = "https://api.x.com/2/users/"
)

type networkNameXFlow struct {
	FlowId       string    `json:"flow_id"`
	NetworkId    server.Id `json:"network_id"`
	UserId       server.Id `json:"user_id"`
	Verifier     string    `json:"verifier,omitempty"`
	SecretSha256 string    `json:"secret_sha256"`
	Platform     string    `json:"platform"`
	ReturnPort   int64     `json:"return_port,omitempty"`
	RedirectUri  string    `json:"redirect_uri,omitempty"`
	// after X's answer
	CodeSha256 string                   `json:"code_sha256,omitempty"`
	Proof      *model.NetworkNameXProof `json:"proof,omitempty"`
}

func networkNameXKey(kind string, id string) string {
	return "network_name_x_" + kind + ":" + id
}

func networkNameXSet(ctx context.Context, kind string, id string, value any, ttl time.Duration) {
	valueJson, err := json.Marshal(value)
	server.Raise(err)
	server.Redis(ctx, func(client server.RedisClient) {
		server.Raise(client.Set(ctx, networkNameXKey(kind, id), valueJson, ttl).Err())
	})
}

func networkNameXGet[T any](ctx context.Context, kind string, id string) (value *T) {
	server.Redis(ctx, func(client server.RedisClient) {
		value = nil
		valueJson, err := client.Get(ctx, networkNameXKey(kind, id)).Bytes()
		if errors.Is(err, redis.Nil) {
			return
		}
		server.Raise(err)
		value = new(T)
		server.Raise(json.Unmarshal(valueJson, value))
	})
	return
}

// Takes the value away, true for the one caller that did.
func networkNameXTake(ctx context.Context, kind string, id string) (taken bool) {
	server.RedisDoOnce(ctx, func(client server.RedisClient) {
		count, err := client.Del(ctx, networkNameXKey(kind, id)).Result()
		server.Raise(err)
		taken = count == 1
	})
	return
}

func newNetworkNameXSecret() string {
	value := make([]byte, 32)
	_, err := rand.Read(value)
	server.Raise(err)
	return base64.RawURLEncoding.EncodeToString(value)
}

func networkNameXSha256(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// Whether the server can send people to X and look after their claims.
func networkNameXReady() (*session.XSignInClient, bool) {
	client, ok := xOAuthClientFunc()
	return client, ok && client.LookupToken != "" && server.NetworkNamesLinked()
}

type networkNameXStart struct {
	flow *networkNameXFlow
	// X's page, and the state it brings back
	url        string
	state      string
	expireTime time.Time
}

// Begins an attempt. secretSha256 is SHA-256 in hex of the secret the app keeps.
func startNetworkNameX(
	clientSession *session.ClientSession,
	redirectRequest *http.Request,
	platform string,
	returnPort int64,
	secretSha256 string,
	now time.Time,
) (*networkNameXStart, error) {
	client, ok := networkNameXReady()
	if !ok {
		return nil, &model.NetworkNameError{Code: model.NetworkNameErrorXOff}
	}
	if secret, err := hex.DecodeString(secretSha256); err != nil || len(secret) != sha256.Size {
		return nil, &model.NetworkNameError{Code: model.NetworkNameErrorFailed}
	}
	platform = strings.ToLower(strings.TrimSpace(platform))
	if _, app := oauthSchemes[platform]; !app && platform != microsoftOAuthWebPlatform && platform != networkNameXTerminalPlatform {
		return nil, &model.NetworkNameError{Code: model.NetworkNameErrorFailed}
	}
	if platform == networkNameXTerminalPlatform && (returnPort < 1024 || 65535 < returnPort) {
		return nil, &model.NetworkNameError{Code: model.NetworkNameErrorFailed}
	}
	ctx := clientSession.Ctx
	if retryAt := takeNetworkNameXAttempt(ctx, clientSession.ByJwt.NetworkId, now); retryAt != nil {
		return nil, &model.NetworkNameError{Code: model.NetworkNameErrorLimit, RetryAt: retryAt}
	}
	flow := &networkNameXFlow{
		FlowId: newNetworkNameXSecret(), NetworkId: clientSession.ByJwt.NetworkId, UserId: clientSession.ByJwt.UserId,
		Verifier: newNetworkNameXSecret(), SecretSha256: strings.ToLower(secretSha256), Platform: platform, ReturnPort: returnPort,
		RedirectUri: xOAuthRedirectUri(redirectRequest, client),
	}
	state := networkNameXStatePrefix + newNetworkNameXSecret()
	networkNameXSet(ctx, "state", state, flow, networkNameXFlowTtl)
	query := url.Values{}
	query.Set("response_type", "code")
	query.Set("client_id", client.ClientId)
	query.Set("redirect_uri", flow.RedirectUri)
	query.Set("scope", networkNameXScope)
	query.Set("state", state)
	query.Set("code_challenge", xOAuthCodeChallenge(flow.Verifier))
	query.Set("code_challenge_method", "S256")
	return &networkNameXStart{flow: flow, url: xOAuthAuthorizeUrl + "?" + query.Encode(), state: state, expireTime: now.Add(networkNameXFlowTtl)}, nil
}

// Counts an attempt of the network, and answers when the next one may be where there were too many.
func takeNetworkNameXAttempt(ctx context.Context, networkId server.Id, now time.Time) *time.Time {
	hour := now.UTC().Truncate(time.Hour)
	key := networkNameXKey("count", fmt.Sprintf("%s:%d", networkId, hour.Unix()))
	var count int64
	server.RedisDoOnce(ctx, func(client server.RedisClient) {
		var err error
		count, err = client.Incr(ctx, key).Result()
		server.Raise(err)
		server.Raise(client.Expire(ctx, key, 2*time.Hour).Err())
	})
	if count <= networkNameXFlowsPerHour {
		return nil
	}
	retryAt := hour.Add(time.Hour)
	return &retryAt
}

// GET /auth/x/callback for these attempts. The browser is nobody's yet: it goes back to the app with a code that is worth
// something only beside the app's secret, or with why there is none.
func networkNameXCallback(w http.ResponseWriter, r *http.Request, state string) {
	// the page's address has X's code and this server's in it
	w.Header().Set("Referrer-Policy", "no-referrer")
	ctx, cancel := context.WithTimeout(r.Context(), 2*networkNameXReadTimeout)
	defer cancel()
	params := r.URL.Query()
	flow := networkNameXGet[networkNameXFlow](ctx, "state", state)
	if flow == nil || !networkNameXTake(ctx, "state", state) {
		http.Error(w, "This page is over. Go back to URnetwork and try again.", http.StatusGone)
		return
	}
	values := url.Values{}
	values.Set("state", state)
	switch code := strings.TrimSpace(params.Get("code")); {
	case params.Get("error") == "access_denied":
		values.Set("error", "access_denied")
	case params.Get("error") != "" || code == "":
		values.Set("error", "x_failed")
	default:
		proof, err := proveNetworkNameX(ctx, flow, code)
		if err != nil {
			glog.Infof("[nname]a sign-in at X for a name ended: %s\n", err)
			values.Set("error", "x_failed")
			break
		}
		returnCode := newNetworkNameXSecret()
		flow.Verifier, flow.CodeSha256, flow.Proof = "", networkNameXSha256(returnCode), proof
		networkNameXSet(ctx, "flow", flow.FlowId, flow, networkNameXFlowTtl)
		values.Set("code", returnCode)
	}
	http.Redirect(w, r, networkNameXReturnLocation(flow, values), http.StatusFound)
}

// Where the attempt's browser goes: the app, ur.io's page, or the port `ur` listens at on the same computer.
func networkNameXReturnLocation(flow *networkNameXFlow, values url.Values) string {
	switch flow.Platform {
	case microsoftOAuthWebPlatform:
		webReturnUrl := xOAuthDefaultWebReturnUrl
		if client, ok := xOAuthClientFunc(); ok && client.WebReturnUrl != "" {
			webReturnUrl = client.WebReturnUrl
		}
		values.Set("name_claim", "1")
		return webReturnUrl + "#" + values.Encode()
	case networkNameXTerminalPlatform:
		return fmt.Sprintf("http://127.0.0.1:%d/x-name?%s", flow.ReturnPort, values.Encode())
	}
	return oauthSchemes[flow.Platform] + "://oauth/x-name?" + values.Encode()
}

type networkNameXUser struct {
	Id        string    `json:"id"`
	Username  string    `json:"username"`
	CreatedAt time.Time `json:"created_at"`
	Parody    bool      `json:"parody"`
}

// Redeems X's code and reads the account it is for, once.
func proveNetworkNameX(ctx context.Context, flow *networkNameXFlow, code string) (*model.NetworkNameXProof, error) {
	client, ok := networkNameXReady()
	if !ok {
		return nil, errors.New("X is not set up")
	}
	accessToken, err := xOAuthExchangeCode(ctx, client, code, flow.RedirectUri, flow.Verifier)
	if err != nil {
		return nil, err
	}
	defer revokeNetworkNameXToken(client, accessToken)
	answer, err := networkNameXUserAt(ctx, networkNameXUserUrl, accessToken)
	if err != nil {
		return nil, err
	}
	user := answer.Data
	if user == nil || user.Id == "" || user.Username == "" || user.CreatedAt.IsZero() {
		return nil, errors.New("X did not return the account")
	}
	return &model.NetworkNameXProof{
		NetworkId: flow.NetworkId, UserId: flow.UserId, XUserId: user.Id, XHandle: strings.TrimPrefix(user.Username, "@"),
		XAccountTime: user.CreatedAt.UTC(), XParody: user.Parody, ProofTime: server.NowUtc(),
	}, nil
}

// Gives the access token back, for which there is no more use. X ends it by itself within two hours where this fails.
func revokeNetworkNameXToken(client *session.XSignInClient, accessToken string) {
	ctx, cancel := context.WithTimeout(context.Background(), networkNameXReadTimeout)
	defer cancel()
	form := url.Values{}
	form.Set("token", accessToken)
	form.Set("token_type_hint", "access_token")
	_, err := server.HttpPostForm(ctx, networkNameXRevokeUrl, form, func(header http.Header) {
		header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(client.ClientId)+":"+url.QueryEscape(client.ClientSecret))))
	}, func(response *http.Response, body []byte) (bool, error) {
		if response.StatusCode != http.StatusOK {
			return false, fmt.Errorf("X answered %d", response.StatusCode)
		}
		return true, nil
	})
	if err != nil {
		glog.Infof("[nname]an access token was not given back at X: %s\n", err)
	}
}

type networkNameXUserAnswer struct {
	Data   *networkNameXUser `json:"data"`
	Errors []struct {
		Title  string `json:"title"`
		Type   string `json:"type"`
		Detail string `json:"detail"`
	} `json:"errors"`
}

func networkNameXUserAt(ctx context.Context, userUrl string, token string) (*networkNameXUserAnswer, error) {
	return server.HttpGet(ctx, userUrl, func(header http.Header) {
		header.Set("Authorization", "Bearer "+token)
	}, func(response *http.Response, body []byte) (*networkNameXUserAnswer, error) {
		answer := &networkNameXUserAnswer{}
		if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusNotFound {
			return nil, fmt.Errorf("X's account lookup answered %d", response.StatusCode)
		}
		if err := json.Unmarshal(body, answer); err != nil {
			return nil, errors.New("X's account lookup answered with an unreadable body")
		}
		return answer, nil
	})
}

// Reads the account of a claim by its id. X answers a deleted and a suspended account as one that isn't found; anything
// else but the account itself says nothing about it, and the claim waits for the next read.
var networkNameXRead = func(ctx context.Context, xUserId string) *model.NetworkNameXReading {
	client, ok := networkNameXReady()
	if !ok {
		return &model.NetworkNameXReading{}
	}
	ctx, cancel := context.WithTimeout(ctx, networkNameXReadTimeout)
	defer cancel()
	answer, err := networkNameXUserAt(ctx, networkNameXLookupUrl+url.PathEscape(xUserId)+"?user.fields=username", client.LookupToken)
	if err != nil {
		glog.Infof("[nname]an account was not read at X: %s\n", err)
		return &model.NetworkNameXReading{}
	}
	if answer.Data != nil {
		if answer.Data.Id != xUserId || answer.Data.Username == "" {
			return &model.NetworkNameXReading{}
		}
		return &model.NetworkNameXReading{Read: true, Handle: answer.Data.Username}
	}
	for _, problem := range answer.Errors {
		if strings.HasSuffix(problem.Type, "/resource-not-found") {
			return &model.NetworkNameXReading{Read: true, Gone: true}
		}
	}
	return &model.NetworkNameXReading{}
}

// Ends an attempt with both halves, from the network and the person it began with. The proof it leaves is theirs alone.
func finishNetworkNameX(clientSession *session.ClientSession, flowId string, secret string, code string) (proofId string, proof *model.NetworkNameXProof, returnErr error) {
	ctx := clientSession.Ctx
	if flowId == "" || 128 < len(flowId) {
		return "", nil, &model.NetworkNameError{Code: model.NetworkNameErrorExpired}
	}
	flow := networkNameXGet[networkNameXFlow](ctx, "flow", flowId)
	if flow == nil || flow.Proof == nil {
		return "", nil, &model.NetworkNameError{Code: model.NetworkNameErrorExpired}
	}
	same := func(text string, wantSha256 string) bool {
		return subtle.ConstantTimeCompare([]byte(networkNameXSha256(text)), []byte(wantSha256)) == 1
	}
	if flow.NetworkId != clientSession.ByJwt.NetworkId || flow.UserId != clientSession.ByJwt.UserId ||
		!same(secret, flow.SecretSha256) || !same(code, flow.CodeSha256) {
		return "", nil, &model.NetworkNameError{Code: model.NetworkNameErrorNotStarted}
	}
	if !networkNameXTake(ctx, "flow", flowId) {
		return "", nil, &model.NetworkNameError{Code: model.NetworkNameErrorExpired}
	}
	proofId = newNetworkNameXSecret()
	networkNameXSet(ctx, "proof", proofId, flow.Proof, networkNameXProofTtl)
	return proofId, flow.Proof, nil
}

// The proof, for the network and the person it is of alone.
func getNetworkNameXProof(clientSession *session.ClientSession, proofId string) (*model.NetworkNameXProof, error) {
	if proofId == "" || 128 < len(proofId) {
		return nil, &model.NetworkNameError{Code: model.NetworkNameErrorExpired}
	}
	proof := networkNameXGet[model.NetworkNameXProof](clientSession.Ctx, "proof", proofId)
	if proof == nil {
		return nil, &model.NetworkNameError{Code: model.NetworkNameErrorExpired}
	}
	if proof.NetworkId != clientSession.ByJwt.NetworkId || proof.UserId != clientSession.ByJwt.UserId {
		return nil, &model.NetworkNameError{Code: model.NetworkNameErrorNotStarted}
	}
	return proof, nil
}

// Reads the account of another claim on the proof's name again, so that a handle that changed hands counts for who has it
// now (S1).
func recheckOtherNetworkNameClaim(ctx context.Context, proof *model.NetworkNameXProof, now time.Time) error {
	other := model.OtherNetworkNameClaim(ctx, proof)
	if other == nil {
		return nil
	}
	return model.CheckNetworkNameClaim(ctx, other.ClaimId, networkNameXRead(ctx, other.XUserId), now)
}

// Reads the account of the claim against the caller's name now, before the holder's word moves the name.
func recheckNetworkNameClaim(clientSession *session.ClientSession, claimId server.Id, now time.Time) error {
	ctx := clientSession.Ctx
	claim := model.GetNetworkNameClaimAgainst(ctx, claimId, clientSession.ByJwt.NetworkId)
	if claim == nil {
		// the model refuses it
		return nil
	}
	reading := networkNameXRead(ctx, claim.XUserId)
	if !reading.Read {
		return &model.NetworkNameError{Code: model.NetworkNameErrorXFailed}
	}
	return model.CheckNetworkNameClaim(ctx, claimId, reading, now)
}
