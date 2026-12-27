package session

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server"
)

// Who made a request, for the record a change keeps of it (the payout wallet
// change trail, model/security_payout_wallet_trail.go). Where RequestChannel
// is what a notice shows, this names the identities the credential carries,
// and where the request came from as the bucket hash of its address
// (server.ClientIpHash: the peppered hash of the address's /29 for IPv4, /56
// for IPv6), never the address. The declared fields are advisory, as in
// RequestChannel; the credential and the ids come from the verified
// credential.
type RequestActor struct {
	// RequestCredential*, or "" when no credential authenticated the request
	Credential   string
	NetworkId    *server.Id
	UserId       *server.Id
	DeviceId     *server.Id
	ClientId     *server.Id
	RootClientId *server.Id
	SessionId    *server.Id
	// declared in X-UR-ClientInfo
	DeviceType   string
	AppVersion   string
	Distribution string
	// the request's Origin header
	BrowserOrigin string
	// the User-Agent header, with any address in it scrubbed, at most
	// RequestActorUserAgentMaxBytes
	UserAgent string
	// hex of the bucket hash of the client address, or "" when the session
	// holds no address or the hash could not be made
	ClientIpHash string
}

const RequestActorUserAgentMaxBytes = 256

// The actor of the request whose session ctx belongs to, for work that runs
// under the session's context (a model write). False under any other context.
// It reads no store: the kind of the actor's session is SessionMintKind.
func RequestActorFromContext(ctx context.Context) (RequestActor, bool) {
	clientSession, ok := ctx.Value(clientObservationContextKey{}).(*ClientSession)
	if !ok || clientSession == nil {
		return RequestActor{}, false
	}
	actor := RequestActor{
		Credential:   requestCredential(clientSession),
		DeviceType:   clientSession.ClientInfo.DeviceType,
		AppVersion:   clientSession.ClientInfo.AppVersion,
		Distribution: clientSession.ClientInfo.Distribution,
	}
	if byJwt := clientSession.ByJwt; byJwt != nil {
		networkId, userId := byJwt.NetworkId, byJwt.UserId
		actor.NetworkId = &networkId
		actor.UserId = &userId
		actor.DeviceId = copyRequestActorId(byJwt.DeviceId)
		actor.ClientId = copyRequestActorId(byJwt.ClientId)
		actor.RootClientId = copyRequestActorId(byJwt.RootClientId)
		actor.SessionId = copyRequestActorId(byJwt.SessionId)
	}
	header := http.Header(clientSession.Header)
	if origins := header.Values("Origin"); len(origins) == 1 {
		actor.BrowserOrigin = origins[0]
	}
	if userAgent := header.Get("User-Agent"); userAgent != "" {
		userAgent = server.ScrubAddrsText(userAgent)
		if RequestActorUserAgentMaxBytes < len(userAgent) {
			userAgent = strings.ToValidUTF8(userAgent[:RequestActorUserAgentMaxBytes], "")
		}
		actor.UserAgent = userAgent
	}
	actor.ClientIpHash = requestActorClientIpHash(clientSession)
	return actor, true
}

func copyRequestActorId(id *server.Id) *server.Id {
	if id == nil {
		return nil
	}
	copied := *id
	return &copied
}

// The hash needs the vault's pepper. A record is kept without it rather than
// failing the change it records, so a missing pepper leaves "".
func requestActorClientIpHash(clientSession *ClientSession) (clientIpHash string) {
	defer func() {
		if recover() != nil {
			clientIpHash = ""
		}
	}()
	hash, _, err := clientSession.ClientAddressHashPort()
	if err != nil {
		return ""
	}
	return hex.EncodeToString(hash[:])
}

// The kind a session was registered with (NetworkSession.Kind: password, sso,
// apple, google, wallet, verify, seedphrase, signup, auth_code, ...), read
// from the session store, or "" when the store holds no such session.
func SessionMintKind(ctx context.Context, networkId server.Id, sessionId server.Id) (kind string, returnErr error) {
	err := server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		value, err := r.HGet(ctx, SessionKey(networkId, "s:"+sessionId.String()), "kind").Result()
		if errors.Is(err, redis.Nil) {
			return nil
		}
		if err != nil {
			return err
		}
		kind = value
		return nil
	})
	return kind, err
}

// Whether a session began with a person's own sign-in, a sign-in code among them, and not with a key, an MCP identity, an
// enrollment, a hosted proxy or a shared device. A lineage of before sessions is one only once a network credential
// carried it: until then its clients may be an API key's. False for a session that the store does not hold.
func SessionSignedIn(ctx context.Context, networkId server.Id, sessionId server.Id) (signedIn bool, returnErr error) {
	err := server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		values, err := r.HMGet(ctx, SessionKey(networkId, "s:"+sessionId.String()), "kind", "network").Result()
		if err != nil {
			return err
		}
		if len(values) != 2 {
			return nil
		}
		kind, _ := values[0].(string)
		network, _ := values[1].(string)
		signedIn = sessionSignedIn(kind, network == "1")
		return nil
	})
	return signedIn, err
}

func sessionSignedIn(kind string, network bool) bool {
	if kind == "" {
		return false
	}
	class := sessionClass(kind, network)
	return class == SessionKindSignin || class == SessionKindCode
}
