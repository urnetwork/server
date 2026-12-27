package session

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// A model write under a request's context reads who made the request: the
// credential the server verified, the ids it carries, what the client
// declared, and the bucket hash of the client address. The address itself is
// in none of it, the user agent included.
func TestRequestActorFromContextNamesTheCredentialAndHashesTheAddress(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "https://api.example/sn/wallet", nil)
	req.RemoteAddr = "203.0.113.7:40001"
	req.Header.Set(ClientInfoHeader, `{"v":1,"device_type":"linux","app_version":"9.9.9"}`)
	req.Header.Set("Origin", "https://ur.io")
	userAgent := "synthetic-agent/1.0 (via 198.51.100.23) " + strings.Repeat("x", 2*RequestActorUserAgentMaxBytes)
	req.Header.Set("User-Agent", userAgent)
	clientSession, err := NewClientSessionFromRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	defer clientSession.Cancel()

	// before authentication, no credential
	actor, ok := RequestActorFromContext(clientSession.Ctx)
	if !ok || actor.Credential != "" || actor.UserId != nil {
		t.Fatalf("an unauthenticated request's actor = %+v, %v", actor, ok)
	}

	networkId, userId, deviceId, clientId, sessionId := server.NewId(), server.NewId(), server.NewId(), server.NewId(), server.NewId()
	signIn := NewByJwt(networkId, userId, "actor", false, false)
	signIn.SessionId = &sessionId
	device := signIn.Client(deviceId, clientId)
	for _, c := range []struct {
		byJwt      *ByJwt
		apiKey     bool
		unsigned   bool
		credential string
		clientId   *server.Id
	}{
		{byJwt: signIn, credential: RequestCredentialSignIn},
		{byJwt: device, credential: RequestCredentialDevice, clientId: &clientId},
		{byJwt: NewByJwt(networkId, userId, "actor", false, false), apiKey: true, credential: RequestCredentialApiKey},
		{byJwt: NewByJwt(networkId, userId, "actor", false, false), unsigned: true, credential: RequestCredentialOAuth},
	} {
		// authentication sets these on the session the context holds
		clientSession.ByJwt = c.byJwt
		clientSession.ApiKeyAuthenticated = c.apiKey
		clientSession.UnsignedIdentity = c.unsigned
		actor, ok := RequestActorFromContext(clientSession.Ctx)
		if !ok || actor.Credential != c.credential {
			t.Fatalf("credential = %q, %v; want %q", actor.Credential, ok, c.credential)
		}
		if channel, _ := RequestChannelFromContext(clientSession.Ctx); channel.Credential != c.credential {
			t.Fatalf("the channel's credential = %q, want %q", channel.Credential, c.credential)
		}
		if actor.NetworkId == nil || *actor.NetworkId != networkId || actor.UserId == nil || *actor.UserId != userId {
			t.Fatalf("%s: network %v user %v", c.credential, actor.NetworkId, actor.UserId)
		}
		if (actor.ClientId == nil) != (c.clientId == nil) || c.clientId != nil && *actor.ClientId != *c.clientId {
			t.Fatalf("%s: client %v, want %v", c.credential, actor.ClientId, c.clientId)
		}
	}

	clientSession.ByJwt, clientSession.ApiKeyAuthenticated, clientSession.UnsignedIdentity = device, false, false
	actor, _ = RequestActorFromContext(clientSession.Ctx)
	if actor.DeviceId == nil || *actor.DeviceId != deviceId || actor.SessionId == nil || *actor.SessionId != sessionId || actor.RootClientId == nil || *actor.RootClientId != clientId {
		t.Fatalf("device %v session %v root %v", actor.DeviceId, actor.SessionId, actor.RootClientId)
	}
	if actor.DeviceType != "linux" || actor.AppVersion != "9.9.9" || actor.BrowserOrigin != "https://ur.io" {
		t.Fatalf("declared %q %q %q", actor.DeviceType, actor.AppVersion, actor.BrowserOrigin)
	}
	if !strings.HasPrefix(actor.UserAgent, "synthetic-agent/1.0 (via [scrubbed]) ") || len(actor.UserAgent) != RequestActorUserAgentMaxBytes {
		t.Fatalf("user agent %q (%d bytes)", actor.UserAgent, len(actor.UserAgent))
	}
	wantHash, err := server.ClientIpHash("203.0.113.7")
	if err != nil {
		t.Fatal(err)
	}
	if actor.ClientIpHash != hex.EncodeToString(wantHash[:]) {
		t.Fatalf("client ip hash %q, want the address bucket's", actor.ClientIpHash)
	}
	encoded, err := json.Marshal(actor)
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"203.0.113.7", "198.51.100.23"} {
		if strings.Contains(string(encoded), address) {
			t.Fatalf("the actor carries the address %s: %s", address, encoded)
		}
	}

	// an address that does not parse is not hashed, and fails nothing
	clientSession.ClientAddress = "synthetic-no-address"
	if actor, ok := RequestActorFromContext(clientSession.Ctx); !ok || actor.ClientIpHash != "" || actor.Credential != RequestCredentialDevice {
		t.Fatalf("an unparseable address: hash %q, credential %q, %v", actor.ClientIpHash, actor.Credential, ok)
	}

	if _, ok := RequestActorFromContext(context.Background()); ok {
		t.Fatal("a context without a request has an actor")
	}
}

// A person's sign-in is told from a key, an enrollment, a proxy and a shared device by the kind its session began with,
// and a lineage of before sessions by a network credential of its own.
func TestSessionSignedIn(t *testing.T) {
	for _, kind := range []string{"password", "sso", "verify", "seedphrase", "signup", MintKindAuthCode} {
		if !sessionSignedIn(kind, false) || !sessionSignedIn(kind, true) {
			t.Errorf("%s is no sign-in", kind)
		}
	}
	for _, kind := range []string{"", MintKindApiKeyClient, MintKindAuthKeyClient, MintKindHostedProxy, MintKindLegacyProxy, MintKindDeviceAdopt} {
		if sessionSignedIn(kind, false) || sessionSignedIn(kind, true) {
			t.Errorf("%q is a sign-in", kind)
		}
	}
	if sessionSignedIn(MintKindLegacy, false) || !sessionSignedIn(MintKindLegacy, true) {
		t.Error("a lineage of before sessions is one before a sign-in carried it, or none after")
	}
}
